package wire

import (
	"fmt"
	"strings"
)

// Paced delivery (PRD-23): several waiting messages become one line, and every message carries a
// marker with its msg_id so that it can be found again in the receiving session's transcript.

// Marker is the text that identifies a message in a transcript.
//
// A msg_id is text the sender chose, so only the characters of an ordinary id are kept: it cannot
// end the comment or start a line of its own.
func Marker(msgID string) string {
	id := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return -1
	}, msgID)
	return "rsap:msg " + id[:min(len(id), 64)]
}

// content is the one string that holds the cross-session message: its opening tag and its body. ok is false
// for a line whose content is anything else (several blocks, no tag), which is never edited.
func content(line []byte) (l *layout, open, body string, ok bool) {
	l, err := locate(line)
	if err != nil || len(l.texts) != 1 || !contentIsString(line, l) {
		return nil, "", "", false
	}
	text, err := decodeString(line, l.texts[0])
	if err != nil {
		return nil, "", "", false
	}
	t, found := findTag([]byte(text), 0, len(text), false)
	end := strings.LastIndex(text, closeTag)
	if !found || end < t.gt+1 || strings.TrimSpace(text[end+len(closeTag):]) != "" {
		return nil, "", "", false
	}
	return l, text[:t.gt+1], text[t.gt+1 : end], true
}

// contentIsString reports whether the located text is message.content itself, not a text block of
// an array (which may stand beside images that an edit would lose track of).
func contentIsString(line []byte, l *layout) bool {
	i := l.texts[0].s - 1
	for i >= 0 && isSpace(line[i]) {
		i--
	}
	if i < 0 || line[i] != ':' {
		return false
	}
	i--
	for i >= 0 && isSpace(line[i]) {
		i--
	}
	return strings.HasSuffix(string(line[:i+1]), `"content"`)
}

func setContent(line []byte, l *layout, text string) []byte {
	s := l.texts[0]
	out := make([]byte, 0, len(line)+len(text)+64)
	out = append(out, line[:s.s]...)
	out = appendJSONString(out, text)
	return append(out, line[s.e:]...)
}

// Mark returns line with the marker of msgID at the end of its body, as an HTML comment. A line it cannot
// edit safely is returned as it is.
func Mark(line []byte, msgID string) []byte {
	l, open, body, ok := content(line)
	if !ok || msgID == "" {
		return line
	}
	return setContent(line, l, open+body+"\n<!-- "+Marker(msgID)+" -->"+closeTag)
}

// Part is one message of a merged line, already rewritten for the receiving machine.
type Part struct {
	MsgID string
	Line  []byte
}

// Mergeable reports whether line can be a part of a merged line.
func Mergeable(line []byte) bool {
	_, _, _, ok := content(line)
	return ok
}

// Merge joins parts (two or more, each Mergeable) into one line, in order. It keeps the first part's
// envelope and opening tag, so the line comes from the first sender; the body names every sender.
//
// Every part starts with a separator holding sep. The body of a part is text its sender chose, so sep
// must be unpredictable: without it a sender could write a separator of its own and put words in
// another session's mouth.
func Merge(parts []Part, sep string) ([]byte, error) {
	var b strings.Builder
	var first *layout
	fmt.Fprintf(&b, "[rsap: %d messages were waiting and are delivered together, oldest first. Each starts with a line \"--- %s\" that names its sender. "+
		"They are separate messages: answer each sender at its own address.]\n", len(parts), sep)
	var open string
	for i, p := range parts {
		l, o, body, ok := content(p.Line)
		if !ok {
			return nil, ErrMalformed
		}
		m, err := Parse(p.Line)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			first, open = l, o
		}
		fmt.Fprintf(&b, "--- %s %d/%d from %s", sep, i+1, len(parts), m.From)
		if m.FromName != "" {
			fmt.Fprintf(&b, " (%s)", attrEscaper.Replace(oneLine(m.FromName)))
		}
		fmt.Fprintf(&b, " %s ---\n", Marker(p.MsgID))
		// a closing tag inside one part must not end the merged message
		b.WriteString(strings.ReplaceAll(body, closeTag, "&lt;/cross-session-message&gt;"))
		b.WriteByte('\n')
	}
	return setContent(parts[0].Line, first, open+b.String()+closeTag), nil
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
