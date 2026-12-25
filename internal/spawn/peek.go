package spawn

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
)

// PeekInfo is what a session is doing (PRD-27 R1), from the end of its transcript.
type PeekInfo struct {
	State     string     `json:"state,omitempty"` // as in TurnResult
	Dialog    string     `json:"dialog,omitempty"`
	Turns     int        `json:"turns"`                    // finished
	TurnSecs  int64      `json:"turn_secs,omitempty"`      // how long the open turn has been running
	QuietSecs int64      `json:"quiet_secs,omitempty"`     // since the last record
	Tools     []PeekTool `json:"tools,omitempty"`          // the last calls, oldest first
	Text      string     `json:"text,omitempty"`           // the last thing it said
	Context   int64      `json:"context_tokens,omitempty"` // read by the model in its last request
	ToolSince *time.Time `json:"tool_since,omitempty"`     // when the last call began, if it is still running
	Stuck     bool       `json:"stuck,omitempty"`          // the turn has written nothing for inspect.stuck_after (R6)
}

// PeekTool is one tool call.
type PeekTool struct {
	Name   string `json:"name"`
	Input  string `json:"input,omitempty"`
	Result string `json:"result"` // ok, error or running
}

const (
	peekBytes = 1 << 20
	peekTools = 5
	peekText  = 500
	peekInput = 120
)

// Peek looks at a background session of this machine.
func (s *Spawner) Peek(id entity.ID) (p PeekInfo, err error) {
	e, _, err := s.lookup(id)
	if err != nil {
		return p, err
	}
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if o := s.other(id); o != nil {
		return s.peekOther(ctx, o)
	}
	r, err := s.Result(ctx, id, 0, 0, 0)
	if err != nil {
		return p, err
	}
	p.State, p.Dialog, p.Turns = r.State, r.Dialog, r.Turns
	path := s.Transcript(e.SessionID)
	if path == "" {
		return p, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return p, wrapErr(CodeSpawnFailed, err, "%v", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return p, wrapErr(CodeSpawnFailed, err, "%v", err)
	}
	cut := st.Size() > peekBytes
	if cut {
		_, _ = f.Seek(-peekBytes, io.SeekEnd)
	}
	b, err := io.ReadAll(io.LimitReader(f, peekBytes))
	if err != nil {
		return p, wrapErr(CodeSpawnFailed, err, "%v", err)
	}
	if cut { // the first line is only part of one
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	p.read(b, time.Now())
	if p.State != TurnWorking && p.State != TurnNeedsInput {
		p.TurnSecs = 0
	}
	return p, nil
}

func (p *PeekInfo) read(b []byte, now time.Time) {
	type call struct {
		PeekTool
		id string
		at time.Time
	}
	var calls []call
	var began, last time.Time
	for _, line := range bytes.Split(b, []byte("\n")) {
		var r struct {
			Type        string          `json:"type"`
			IsMeta      bool            `json:"isMeta"`
			Origin      json.RawMessage `json:"origin"`
			IsSidechain bool            `json:"isSidechain"`
			Time        time.Time       `json:"timestamp"`
			Message     struct {
				Content json.RawMessage `json:"content"`
				Usage   struct {
					In     int64 `json:"input_tokens"`
					Read   int64 `json:"cache_read_input_tokens"`
					Create int64 `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &r) != nil || r.IsSidechain {
			continue
		}
		if !r.Time.IsZero() {
			last = r.Time
		}
		var blocks []struct {
			Type    string          `json:"type"`
			ID      string          `json:"id"`
			ToolID  string          `json:"tool_use_id"`
			Name    string          `json:"name"`
			Input   json.RawMessage `json:"input"`
			IsError bool            `json:"is_error"`
		}
		_ = json.Unmarshal(r.Message.Content, &blocks)
		switch r.Type {
		case "user":
			answer := false
			for _, x := range blocks {
				if x.Type != "tool_result" {
					continue
				}
				answer = true
				for i := range calls {
					if calls[i].id == x.ToolID {
						if calls[i].Result = "ok"; x.IsError {
							calls[i].Result = "error"
						}
					}
				}
			}
			if !answer && (!r.IsMeta || fromPeer(r.Origin)) {
				began = r.Time
			}
		case "assistant":
			if t := assistantText(r.Message.Content); t != "" {
				p.Text = Printable(clip(redact(clip(t, 4*peekText)), peekText))
			}
			if n := r.Message.Usage.In + r.Message.Usage.Read + r.Message.Usage.Create; n > 0 {
				p.Context = n
			}
			for _, x := range blocks {
				if x.Type == "tool_use" {
					calls = append(calls, call{PeekTool{Name: heading(x.Name), Input: inputLine(x.Input), Result: "running"}, x.ID, r.Time})
				}
			}
		}
	}
	for _, c := range calls[max(0, len(calls)-peekTools):] {
		p.Tools = append(p.Tools, c.PeekTool)
	}
	if n := len(calls); n > 0 && calls[n-1].Result == "running" && !calls[n-1].at.IsZero() {
		p.ToolSince = &calls[n-1].at
	}
	if !began.IsZero() {
		p.TurnSecs = max(int64(now.Sub(began).Seconds()), 0)
	}
	if !last.IsZero() {
		p.QuietSecs = max(int64(now.Sub(last).Seconds()), 0)
	}
}

// inputLine is the most telling value of a tool's input, on one line.
func inputLine(raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range append([]string{"command", "file_path", "path", "pattern", "url", "query", "description", "prompt"}, keys...) {
		switch v := m[k].(type) {
		case string:
			if v = strings.Join(strings.Fields(v), " "); v != "" {
				if v = Printable(redact(clip(v, 8*peekInput))); len(v) > peekInput {
					v = strings.ToValidUTF8(v[:peekInput], "") + "..."
				}
				return v
			}
		case float64, bool:
			return fmt.Sprintf("%s=%v", k, v)
		}
	}
	return ""
}

var secretRe = lazyre.New(`(?i)\b(sk-[a-z0-9_-]{8,}|gh[pousr]_[a-z0-9]{8,}|github_pat_[a-z0-9_]{8,}|xox[a-z]-[a-z0-9-]{8,}|AKIA[0-9A-Z]{12,}|rsap1\.[a-z0-9._-]+)|((?:bearer|(?:[a-z0-9_]*(?:token|secret|password|passwd|api_?key)))["']?\s*[=: ]\s*["']?)[^\s"']{6,}`)

// redact hides what looks like a credential. It is a courtesy, not a guarantee.
func redact(s string) string {
	return moreSecretRe.ReplaceAllString(secretRe.ReplaceAllString(s, "${2}[redacted]"), "${1}${2}[redacted]${3}")
}
