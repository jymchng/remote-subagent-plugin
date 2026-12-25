package spawn

import (
	"github.com/jymchng/remote-subagent-plugin/internal/entity"

	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// turnState is what a transcript says so far (PRD-11 P11-R5, P11-R6).
//
// A turn has finished when the transcript gains one more
// {"type":"system","subtype":"turn_duration"} record (golden/turn-duration.jsonl). A turn
// the API refused (an unknown model, say) ends with an API-error reply and no
// turn_duration, so that counts too, as rsap/remote.py does.
type turnState struct {
	turns   int      // finished turns
	model   string   // last requestedModel
	agent   string   // last agentSetting
	replies []string // replies[i] is the last assistant text of finished turn i
	errs    []bool   // errs[i] is true when turn i ended with an API error
}

func (t turnState) reply(i int) string {
	if i < 0 || i >= len(t.replies) {
		return ""
	}
	return t.replies[i]
}

func (t turnState) apiError(i int) bool {
	return i >= 0 && i < len(t.errs) && t.errs[i]
}

type transcriptRecord struct {
	Type              string          `json:"type"`
	Subtype           string          `json:"subtype"`
	IsMeta            bool            `json:"isMeta"`
	Origin            json.RawMessage `json:"origin"`
	IsSidechain       bool            `json:"isSidechain"`
	IsAPIErrorMessage bool            `json:"isApiErrorMessage"`
	RequestedModel    string          `json:"requestedModel"`
	AgentSetting      string          `json:"agentSetting"`
	Message           struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// tailer reads a transcript incrementally: only the bytes appended since the last poll
// are parsed, and a half-written last line waits for the next poll.
type tailer struct {
	pattern string
	path    string
	file    os.FileInfo
	off     int64
	partial []byte
	st      turnState
	open    bool   // a user record has been seen since the last turn ended
	cur     string // last assistant text of the open turn
}

func (s *Spawner) newTailer(sessionID string) *tailer {
	return &tailer{pattern: filepath.Join(s.cfg.ClaudeHome, "projects", "*", sessionID+".jsonl")}
}

// poll reads whatever is new and returns the state so far.
func (t *tailer) poll() turnState {
	if t.path == "" {
		m, _ := filepath.Glob(t.pattern)
		if len(m) == 0 {
			return t.st
		}
		t.path = m[0]
	}
	f, err := os.Open(t.path)
	if err != nil {
		t.path = "" // it may be in another directory now
		return t.st
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil {
		if fi.Size() < t.off || t.file != nil && !os.SameFile(t.file, fi) {
			*t = tailer{pattern: t.pattern, path: t.path} // truncated or replaced: start over
		}
		t.file = fi
	}
	if _, err := f.Seek(t.off, io.SeekStart); err != nil {
		return t.st
	}
	buf := make([]byte, 256<<10) // a long transcript is not held in memory
	for {
		n, err := f.Read(buf)
		t.off += int64(n)
		b := buf[:n]
		for len(b) > 0 {
			i := bytes.IndexByte(b, '\n')
			if i < 0 {
				t.partial = append(t.partial, b...)
				break
			}
			if len(t.partial) > 0 {
				t.partial = append(t.partial, b[:i]...)
				t.feed(t.partial)
				t.partial = nil
			} else {
				t.feed(b[:i])
			}
			b = b[i+1:]
		}
		if err != nil {
			return t.st
		}
	}
}

// tails keeps the tailers of sessions that are looked at again and again, so that each look reads only what is new.
type tails struct {
	mu sync.Mutex
	m  map[string]*sharedTail
}

type sharedTail struct {
	mu   sync.Mutex
	tl   *tailer
	used time.Time // tails.mu
}

const maxTails = 128

// tail is what the transcript says now, whether a turn is open, and where the transcript is.
func (s *Spawner) tail(sessionID string) (st turnState, open bool, path string) {
	s.tails.mu.Lock()
	x := s.tails.m[sessionID]
	if x == nil {
		if s.tails.m == nil {
			s.tails.m = map[string]*sharedTail{}
		}
		if len(s.tails.m) >= maxTails {
			old := ""
			for id, y := range s.tails.m {
				if old == "" || y.used.Before(s.tails.m[old].used) {
					old = id
				}
			}
			delete(s.tails.m, old)
		}
		x = &sharedTail{tl: s.newTailer(sessionID)}
		s.tails.m[sessionID] = x
	}
	x.used = time.Now()
	s.tails.mu.Unlock()
	x.mu.Lock()
	defer x.mu.Unlock()
	st = x.tl.poll()
	if x.tl.path == "" { // there is none, or not any more
		x.tl = s.newTailer(sessionID)
		return turnState{}, false, ""
	}
	return st, x.tl.open, x.tl.path
}

func (t *tailer) feed(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var r transcriptRecord
	if json.Unmarshal(line, &r) != nil {
		return
	}
	if r.RequestedModel != "" {
		t.st.model = r.RequestedModel
	}
	if r.AgentSetting != "" {
		t.st.agent = r.AgentSetting
	}
	if r.IsSidechain {
		return
	}
	if r.Type == "assistant" {
		if txt := assistantText(r.Message.Content); txt != "" {
			t.cur = txt
		}
	}
	switch begins, ends := r.turn(t.open); {
	case begins:
		t.open = true
		t.cur = ""
	case ends:
		t.endTurn(r.Type == "assistant")
	}
}

// turn says whether the record begins a turn or ends one. open: one is running.
func (r *transcriptRecord) turn(open bool) (begins, ends bool) {
	switch {
	case r.IsSidechain:
		return false, false
	case r.Type == "user":
		return !r.IsMeta || fromPeer(r.Origin), false
	case r.Type == "assistant":
		return false, r.IsAPIErrorMessage && open
	}
	return false, r.Type == "system" && r.Subtype == "turn_duration"
}

func (t *tailer) endTurn(apiErr bool) {
	t.st.turns++
	t.st.replies = append(t.st.replies, t.cur)
	t.st.errs = append(t.st.errs, apiErr)
	t.open, t.cur = false, ""
}

// fromPeer: a message of another session, which starts a turn although Claude Code (2.1.356) marks the record as meta.
func fromPeer(origin json.RawMessage) bool {
	var o struct {
		Kind string `json:"kind"`
	}
	return len(origin) > 0 && json.Unmarshal(origin, &o) == nil && o.Kind == "peer"
}

// assistantText joins the text blocks of one assistant message.
func assistantText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, strings.TrimSpace(b.Text))
		}
	}
	return strings.Join(parts, "\n")
}

// InTranscript reports whether text shows in a session's transcript as something the session was given: not in the
// model's own output, and not only in a queue-operation record, which Claude Code writes when a message arrives
// while a turn is running, before the session gets it.
func (s *Spawner) InTranscript(sessionID, text string) bool {
	if sessionID == "" {
		return false
	}
	if (entity.Entity{SessionID: sessionID}).With() != "" {
		return true // its agent took the message into the conversation when it accepted it
	}
	paths, _ := filepath.Glob(filepath.Join(s.cfg.ClaudeHome, "projects", "*", sessionID+".jsonl"))
	for _, p := range paths {
		if fileHasLine(p, []byte(text)) {
			return true
		}
	}
	return false
}

func fileHasLine(path string, text []byte) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if bytes.Contains(line, text) {
			var rec transcriptRecord
			if json.Unmarshal(line, &rec) == nil && rec.Type != "assistant" && rec.Type != "queue-operation" {
				return true
			}
		}
		if err != nil {
			return false
		}
	}
}

// snapshotTranscript reads a session's transcript once.
func (s *Spawner) snapshotTranscript(sessionID string) turnState {
	st, _, _ := s.tail(sessionID)
	return st
}

// waitTurn polls the transcript until more than base turns have finished, ctx is done, or
// the spawner closes. It returns the last state it saw either way.
func (s *Spawner) waitTurn(ctx context.Context, sessionID string, base int) (turnState, bool) {
	tl := s.newTailer(sessionID)
	tick := time.NewTicker(s.cfg.PollInterval)
	defer tick.Stop()
	for {
		st := tl.poll()
		if st.turns > base {
			return st, true
		}
		select {
		case <-ctx.Done():
			return st, false
		case <-s.ctx.Done():
			return st, false
		case <-tick.C:
		}
	}
}
