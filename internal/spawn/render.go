package spawn

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
)

// Transcripts as text (PRD-27 R2, R5). What a session has read and said is not trusted: every line of it is indented,
// so that it cannot pass for a heading, credentials are hidden, and no control character is left.

const (
	renderLines = 20
	renderTool  = 8 << 10  // bytes of a tool's input or result
	renderText  = 64 << 10 // of what was said
)

// renderLine renders one line of a transcript, n bytes long. "" when there is nothing to show; line is nil when it was
// too long to read.
func renderLine(line []byte, n int64) string {
	if line == nil {
		return section("", "record", fmt.Sprintf("[a record of %d MiB is not shown]", n>>20), renderTool, 1)
	}
	var r struct {
		transcriptRecord
		Time     time.Time `json:"timestamp"`
		Duration float64   `json:"durationMs"`
	}
	if json.Unmarshal(line, &r) != nil || r.IsSidechain {
		return ""
	}
	at := ""
	if !r.Time.IsZero() {
		at = r.Time.UTC().Format("2006-01-02 15:04:05Z ")
	}
	switch {
	case r.Type == "system" && r.Subtype == "turn_duration":
		who := "turn ended"
		if r.Duration > 0 {
			who += " after " + (time.Duration(r.Duration) * time.Millisecond).Round(100*time.Millisecond).String()
		}
		return section(at, who, "", 0, 0)
	case r.Type != "user" && r.Type != "assistant":
		return ""
	}
	who, results := r.Type, true
	switch {
	case r.Type == "assistant" && r.IsAPIErrorMessage:
		who = "assistant (API error)"
	case fromPeer(r.Origin):
		who = "message"
	case r.Type == "user" && r.IsMeta:
		results = false // instructions that Claude Code adds
	}
	var s string
	if json.Unmarshal(r.Message.Content, &s) == nil {
		if strings.TrimSpace(s) == "" || !results {
			return ""
		}
		return section(at, who, s, renderText, 0)
	}
	var blocks []struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Name    string          `json:"name"`
		Input   json.RawMessage `json:"input"`
		Content json.RawMessage `json:"content"`
		IsError bool            `json:"is_error"`
	}
	if json.Unmarshal(r.Message.Content, &blocks) != nil {
		return ""
	}
	var b strings.Builder
	for _, x := range blocks {
		switch x.Type {
		case "text":
			if strings.TrimSpace(x.Text) != "" && results {
				b.WriteString(section(at, who, x.Text, renderText, 0))
			}
		case "image", "document":
			b.WriteString(section(at, who, "["+x.Type+"]", renderText, 0))
		case "tool_use":
			b.WriteString(section(at, "tool "+heading(x.Name), inputText(x.Input), renderTool, renderLines))
		case "tool_result":
			who := "result"
			if x.IsError {
				who = "result (error)"
			}
			b.WriteString(section(at, who, resultBody(x.Content), renderTool, renderLines))
		}
	}
	return b.String()
}

// renderTurn renders a turn of a session of another agent: its tool calls, and what it said last.
func renderTurn(n int, t agent.Turn) (parts []string) {
	at := fmt.Sprintf("turn %d ", n)
	for _, x := range t.Tools {
		parts = append(parts, section(at, "tool "+heading(x.Name)+" ("+heading(x.Result)+")", x.Input, renderTool, renderLines))
	}
	if strings.TrimSpace(t.Text) != "" {
		who := "assistant"
		if t.Failed {
			who = "assistant (failed)"
		}
		parts = append(parts, section(at, who, t.Text, renderText, 0))
	}
	return parts
}

// section is a heading and a body, cut to size bytes and, unless it is 0, to so many lines.
func section(at, who, body string, size, lines int) string {
	var b strings.Builder
	b.WriteString("== " + at + who + "\n")
	if len(body) > 2*size {
		body = strings.ToValidUTF8(body[:2*size], "") + "\n[cut]"
	}
	// Redacted before it is cut: half a key is not recognised.
	body = strings.TrimRight(clip(Printable(redact(body)), size), " \t\n")
	if body == "" {
		return b.String()
	}
	all := strings.Split(body, "\n")
	left := 0
	if lines > 0 && len(all) > lines {
		all, left = all[:lines], len(all)-lines
	}
	for _, l := range all {
		b.WriteString("  " + l + "\n")
	}
	if left > 0 {
		fmt.Fprintf(&b, "  [%d more lines]\n", left)
	}
	return b.String()
}

func heading(s string) string {
	s = strings.Join(strings.Fields(Printable(s)), " ")
	if len(s) > 80 {
		s = strings.ToValidUTF8(s[:80], "") + "..."
	}
	return s
}

// inputText is the input of a tool: its only value, or one "name: value" for each.
func inputText(raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return string(raw)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var l []string
	for _, k := range keys {
		v, ok := m[k].(string)
		if !ok {
			b, _ := json.Marshal(m[k])
			v = string(b)
		}
		if len(v) > 2*renderTool {
			v = strings.ToValidUTF8(v[:2*renderTool], "")
		}
		if len(keys) == 1 && !secretRe.MatchString(k+": "+v) {
			return v
		}
		l = append(l, k+": "+v)
	}
	return strings.Join(l, "\n")
}

func resultBody(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct{ Type, Text string }
	if json.Unmarshal(raw, &blocks) != nil {
		return string(raw)
	}
	var l []string
	for _, x := range blocks {
		if x.Type == "text" {
			l = append(l, x.Text)
		} else {
			l = append(l, "["+x.Type+"]")
		}
	}
	return strings.Join(l, "\n")
}

// Printable makes control characters visible, so that text of a session cannot steer a terminal: escape sequences,
// carriage returns, and the characters that turn the direction of writing or hide. Newlines and tabs stay.
func Printable(s string) string {
	clean := true
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 && c != '\n' && c != '\t' || c >= 0x7f {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1, r < 0x20 && r != '\n' && r != '\t', r == 0x7f:
			fmt.Fprintf(&b, "\\x%02x", s[i])
		case r >= 0x80 && r < 0xa0, r == 0x200b, r == 0x200e, r == 0x200f, r >= 0x2028 && r <= 0x202e, r >= 0x2060 && r <= 0x2069, r == 0xfeff:
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	return b.String()
}

// moreSecretRe is what secretRe does not know: private keys, signed web tokens, and passwords in headers and addresses.
var moreSecretRe = lazyre.New(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)|\beyJ[\w-]{8,}\.[\w-]{8,}\.[\w-]{8,}|((?i:authorization["']?\s*[:=]\s*["']?[a-z]+\s+))[^\s"']+|(://[^\s/:@]+:)[^\s/@]+(@)`)
