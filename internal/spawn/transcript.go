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
		return t.st
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() < t.off {
		*t = tailer{pattern: t.pattern, path: t.path} // truncated or replaced: start over
	}
	if _, err := f.Seek(t.off, io.SeekStart); err != nil {
		return t.st
	}
	b, err := io.ReadAll(f)
	if err != nil && len(b) == 0 {
		return t.st
	}
	t.off += int64(len(b))
	b = append(t.partial, b...)
	t.partial = nil
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			t.partial = append([]byte(nil), b...)
			break
		}
		t.feed(b[:i])
		b = b[i+1:]
	}
	return t.st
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
	switch {
	case r.Type == "user" && (!r.IsMeta || fromPeer(r.Origin)):
		t.open = true
		t.cur = ""
	case r.Type == "assistant":
		if txt := assistantText(r.Message.Content); txt != "" {
			t.cur = txt
		}
		if r.IsAPIErrorMessage && t.open {
			t.endTurn(true)
		}
	case r.Type == "system" && r.Subtype == "turn_duration":
		t.endTurn(false)
	}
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
	return s.newTailer(sessionID).poll()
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
