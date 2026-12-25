package spawn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"os"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// The transcript of a session, for `rsap log` (PRD-27 R2, R3). It is read in parts, and of a long file only the parts
// that are asked for. Only whole lines count: Claude Code may be in the middle of writing the last one.

const (
	logChunk  = 256 << 10 // of raw bytes, or of text, in one reply
	logRead   = 4 << 20   // of the file, for one reply of text
	logLine   = 16 << 20  // a longer record is not rendered
	logMarks  = 32
	logSum    = 1 << 10 // bytes that a mark covers
	logSettle = time.Second
	// DefaultLog is how many records are shown when nobody says.
	DefaultLog = 20
)

// Log reads the next part of the transcript of a background session of this machine. It never returns part of a record,
// except with Raw, where a long one comes in several replies.
func (s *Spawner) Log(ctx context.Context, id entity.ID, q meshproto.LogRequest) (r meshproto.LogReply, err error) {
	e, _, err := s.lookup(id)
	if err != nil {
		return r, err
	}
	if q.N < 0 || q.Turn < 0 || q.At != nil && (q.At.Off < 0 || len(q.At.Marks) > 2*logMarks) {
		return r, newErr(CodeBadRequest, "malformed log request")
	}
	if e.With() != "" {
		return s.logOther(ctx, id, q)
	}
	deadline := time.Now().Add(time.Duration(q.WaitMS) * time.Millisecond)
	if !q.Follow {
		deadline = time.Now().Add(5 * logSettle)
	}
	var odd os.FileInfo // the file as it was when it first did not fit the cursor, and since when
	var oddAt time.Time
	for {
		f, st := openLog(s.Transcript(e.SessionID))
		if f == nil && q.At == nil && !q.Follow {
			return meshproto.LogReply{Done: true}, nil // it has said nothing yet
		}
		if f != nil {
			switch {
			case q.At == nil:
				r, err = logStart(ctx, f, st.Size(), q)
				if err == nil {
					q.At = &r.At
				}
			case !fits(f, st.Size(), *q.At):
				// It may be in the middle of being written again: only what stays as it is for a moment is believed.
				if odd == nil || odd.Size() != st.Size() || !odd.ModTime().Equal(st.ModTime()) {
					odd, oddAt = st, time.Now()
				} else if time.Since(oddAt) >= logSettle {
					r.Replaced, r.At = true, rewind(f, st.Size(), *q.At)
					q.At = &r.At
				}
			default:
				odd = nil
			}
			if err == nil && q.At != nil && odd == nil || r.Replaced {
				r.At = *q.At
				err = s.logPart(ctx, f, st.Size(), q, &r)
			}
			f.Close()
			if err != nil || len(r.Data) > 0 || r.Done || r.Replaced {
				return r, err
			}
		}
		if !time.Now().Before(deadline) {
			switch {
			case !q.Follow:
				return r, newErr(CodeSpawnFailed, "the transcript is gone, or is being replaced: try again")
			case q.At != nil:
				r.At = *q.At
			default: // there is none yet: all of it will be new
				r.At = meshproto.LogCursor{Sum: fnv.New64a().Sum64()}
			}
			return r, nil
		}
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case <-s.ctx.Done():
			return r, newErr(CodeClosed, "spawner is closed")
		case <-time.After(s.cfg.PollInterval):
		}
	}
}

func openLog(path string) (*os.File, os.FileInfo) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, nil
	}
	return f, st
}

// logPart fills r with what comes after r.At.
func (s *Spawner) logPart(ctx context.Context, f io.ReaderAt, size int64, q meshproto.LogRequest, r *meshproto.LogReply) error {
	at := &r.At
	if size == at.Off && (q.Follow || at.Off >= at.End) {
		r.Done = !q.Follow
		return nil
	}
	end, err := lastLine(f, size)
	if err != nil {
		return logErr(err)
	}
	if !q.Follow {
		end = min(end, at.End)
	}
	if at.Off >= end {
		r.Done = !q.Follow
		return nil
	}
	var ends []int64 // of the records passed
	if q.Raw {
		b := make([]byte, min(logChunk, end-at.Off))
		if _, err := f.ReadAt(b, at.Off); err != nil {
			return logErr(err)
		}
		for i := len(b) - 1; i >= 0 && len(ends) < logMarks; i-- {
			if b[i] == '\n' {
				ends = append([]int64{at.Off + int64(i) + 1}, ends...)
			}
		}
		r.Data = b
		at.Off += int64(len(b))
	} else {
		began := at.Off
		br := bufio.NewReaderSize(io.NewSectionReader(f, at.Off, end-at.Off), 64<<10)
		for at.Off < end && at.Off-began < logRead && len(r.Data) < logChunk && ctx.Err() == nil {
			line, n, err := readLine(br, logLine)
			if err != nil {
				return logErr(err)
			}
			r.Data = append(r.Data, renderLine(line, n)...)
			at.Off += n
			if ends = append(ends, at.Off); len(ends) > logMarks {
				ends = ends[1:]
			}
		}
	}
	for _, off := range ends {
		at.Marks = append(at.Marks, meshproto.LogMark{Off: off, Sum: sumBefore(f, off)})
	}
	at.Marks = at.Marks[max(0, len(at.Marks)-logMarks):]
	at.Sum = sumBefore(f, at.Off)
	r.Done = !q.Follow && at.Off >= end
	return nil
}

func logErr(err error) error {
	return wrapErr(CodeSpawnFailed, err, "cannot read the transcript: %v", err)
}

// logStart finds where to begin.
func logStart(ctx context.Context, f io.ReaderAt, size int64, q meshproto.LogRequest) (r meshproto.LogReply, err error) {
	end, err := lastLine(f, size)
	if err != nil {
		return r, logErr(err)
	}
	r.At.End = end
	switch {
	case q.Turn > 0:
		r.At.Off, r.At.End, err = findTurn(ctx, f, end, q.Turn)
	case q.N > 0:
		r.At.Off, err = lastRecords(ctx, f, end, q.N, !q.Raw)
	default:
		r.At.Off = end
	}
	if err != nil {
		if CodeOf(err) == "" && ctx.Err() == nil {
			err = logErr(err)
		}
		return r, err
	}
	r.At.Sum = sumBefore(f, r.At.Off)
	r.At.Marks = []meshproto.LogMark{{Off: r.At.Off, Sum: r.At.Sum}}
	return r, nil
}

// lastLine is the end of the last whole line.
func lastLine(f io.ReaderAt, size int64) (int64, error) {
	buf := make([]byte, 64<<10)
	for size > 0 {
		b := buf[:min(int64(len(buf)), size)]
		if _, err := f.ReadAt(b, size-int64(len(b))); err != nil {
			return 0, err
		}
		if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
			return size - int64(len(b)) + int64(i) + 1, nil
		}
		size -= int64(len(b))
	}
	return 0, nil
}

// lastRecords is where the last n records before end begin; shown: only those count that rendering shows. It reads
// backwards, no further than it must.
func lastRecords(ctx context.Context, f io.ReaderAt, end int64, n int, shown bool) (int64, error) {
	for off := end; off > 0; {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		begin, err := lastLine(f, off-1) // off-1 leaves out the newline that ends this record
		if err != nil {
			return 0, err
		}
		counts := true
		if shown {
			var line []byte
			if off-begin <= logLine {
				line = make([]byte, off-begin)
				if _, err := f.ReadAt(line, begin); err != nil {
					return 0, err
				}
			}
			counts = renderLine(line, off-begin) != ""
		}
		if counts {
			if n--; n == 0 {
				return begin, nil
			}
		}
		off = begin
	}
	return 0, nil
}

// findTurn is where a turn begins and ends. Turns are counted as `rsap result --turn` counts them.
func findTurn(ctx context.Context, f io.ReaderAt, end int64, turn int) (from, to int64, err error) {
	br := bufio.NewReaderSize(io.NewSectionReader(f, 0, end), 256<<10)
	done, open, off := 0, false, int64(0)
	for off < end {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		line, n, err := readLine(br, logLine)
		if err != nil {
			return 0, 0, err
		}
		off += n
		var rec transcriptRecord
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		switch begins, ends := rec.turn(open); {
		case begins:
			open = true
		case ends:
			open = false
			if done++; done == turn {
				return from, off, nil
			}
			from = off
		}
	}
	if open && turn == done+1 {
		return from, end, nil
	}
	return 0, 0, newErr(CodeBadRequest, "the session has finished %d turn(s), so there is no turn %d", done, turn)
}

// readLine reads one line, newline included, and its length. Of one longer than most it keeps nothing.
func readLine(br *bufio.Reader, most int64) (line []byte, n int64, err error) {
	for {
		b, err := br.ReadSlice('\n')
		n += int64(len(b))
		if n <= most {
			line = append(line, b...)
		} else {
			line = nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, n, err
		}
	}
}

// sumBefore is a hash of the bytes before off.
func sumBefore(f io.ReaderAt, off int64) uint64 {
	b := make([]byte, min(off, logSum))
	if _, err := f.ReadAt(b, off-int64(len(b))); err != nil && len(b) > 0 {
		return 0
	}
	h := fnv.New64a()
	h.Write(b)
	return h.Sum64()
}

func fits(f io.ReaderAt, size int64, at meshproto.LogCursor) bool {
	return at.Off <= size && sumBefore(f, at.Off) == at.Sum
}

// rewind is the last place that the file and what was read of its forerunner share, as far as the marks tell.
func rewind(f io.ReaderAt, size int64, at meshproto.LogCursor) meshproto.LogCursor {
	for i := len(at.Marks) - 1; i >= 0; i-- {
		if m := at.Marks[i]; m.Off >= 0 && m.Off <= size && sumBefore(f, m.Off) == m.Sum {
			return meshproto.LogCursor{Off: m.Off, Sum: m.Sum, End: at.End, Marks: at.Marks[:i+1]}
		}
	}
	return meshproto.LogCursor{Sum: sumBefore(f, 0), End: at.End}
}

// logOther shows what RSAP itself keeps of the turns of a session of another agent.
func (s *Spawner) logOther(ctx context.Context, id entity.ID, q meshproto.LogRequest) (r meshproto.LogReply, err error) {
	o := s.other(id)
	if o == nil {
		return r, newErr(CodeUnknownSession, "%s has no record of the session %s", s.cfg.Machine, id)
	}
	if q.Raw || q.Follow {
		return r, newErr(CodeNotSupported, "%s keeps its transcript in a form of its own: --raw and --follow are only for sessions of Claude Code", agent.Title(o.s.Agent))
	}
	if _, err := s.resultOther(ctx, o, 0, 0, 0); err != nil {
		return r, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if q.Turn > len(o.turns) {
		return r, newErr(CodeBadRequest, "the session has begun %d turn(s), so there is no turn %d", len(o.turns), q.Turn)
	}
	var parts []string
	for i, t := range o.turns {
		if q.Turn == 0 || q.Turn == i+1 {
			parts = append(parts, renderTurn(i+1, t)...)
		}
	}
	if q.Turn == 0 {
		parts = parts[max(0, len(parts)-q.N):]
	}
	for len(parts) > 1 && len(strings.Join(parts, "")) > 4<<20 { // one reply has to hold it
		parts = parts[1:]
	}
	return meshproto.LogReply{Data: []byte(strings.Join(parts, "")), Done: true}, nil
}
