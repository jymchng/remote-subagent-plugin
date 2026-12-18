// Package wire parses and rewrites the NDJSON lines that Claude Code sessions
// exchange over their messaging sockets (the "cross-session" line).
//
// A line looks like
//
//	{"msgV":1,"msg_id":"..","type":"user","priority":"next","from":"uds:/p.sock",
//	 "message":{"role":"user","content":"<cross-session-message from=\"uds:/p.sock\"
//	 from-name=\"x\">body</cross-session-message>"}}
//
// The router must change who the message appears to come from without
// disturbing anything else, so RewriteFrom works on the raw bytes with a small
// JSON scanner and splices replacement text into exactly the spans it owns:
// every top-level "from" value and the from= / from-name= attributes of the
// opening <cross-session-message> tag. Every other byte is copied verbatim
// (same escapes, same key order, same whitespace).
//
// Reference implementation: rsap/wire.py (rewrite_from).
package wire

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Errors returned by Parse and RewriteFrom.
var (
	ErrMalformed = errors.New("wire: malformed cross-session line")
	ErrNoFrom    = errors.New("wire: line has no top-level from")
)

const (
	tagName  = "<cross-session-message"
	closeTag = "</cross-session-message>"
	maxDepth = 64
)

// Msg is the information the router needs from a line.
type Msg struct {
	From     string // top-level "from" (last occurrence wins, like JSON.parse)
	MsgID    string // top-level "msg_id", may be empty
	Type     string // top-level "type", may be empty
	FromName string // from-name attribute of the cross-session tag, may be empty
	TagFrom  string // from attribute of the cross-session tag, may be empty
	Body     string // decoded text between the opening and closing tag
	Tagged   bool   // a <cross-session-message> tag was found
}

type span struct{ s, e int }

type layout struct {
	from  []span // every top-level "from" string value (raw, with quotes)
	msgID span
	typ   span
	texts []span // "text" strings (or the content string) of the last message.content
}

// ---------------------------------------------------------------- scanner

func skipWS(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

// scanString returns the index just after the closing quote of the string at b[i].
func scanString(b []byte, i int) (int, error) {
	if i >= len(b) || b[i] != '"' {
		return 0, ErrMalformed
	}
	i++
	for i < len(b) {
		c := b[i]
		switch {
		case c == '"':
			return i + 1, nil
		case c == '\\':
			if i+1 >= len(b) {
				return 0, ErrMalformed
			}
			switch b[i+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i += 2
			case 'u':
				if i+6 > len(b) {
					return 0, ErrMalformed
				}
				for _, h := range b[i+2 : i+6] {
					if !(h >= '0' && h <= '9' || h >= 'a' && h <= 'f' || h >= 'A' && h <= 'F') {
						return 0, ErrMalformed
					}
				}
				i += 6
			default:
				return 0, ErrMalformed
			}
		case c < 0x20:
			return 0, ErrMalformed
		default:
			i++
		}
	}
	return 0, ErrMalformed
}

func scanValue(b []byte, i, depth int) (int, error) {
	if depth > maxDepth {
		return 0, ErrMalformed
	}
	i = skipWS(b, i)
	if i >= len(b) {
		return 0, ErrMalformed
	}
	switch b[i] {
	case '"':
		return scanString(b, i)
	case '{':
		return eachField(b, i, depth, nil)
	case '[':
		i = skipWS(b, i+1)
		if i < len(b) && b[i] == ']' {
			return i + 1, nil
		}
		for {
			e, err := scanValue(b, i, depth+1)
			if err != nil {
				return 0, err
			}
			i = skipWS(b, e)
			if i >= len(b) {
				return 0, ErrMalformed
			}
			if b[i] == ',' {
				i++
				continue
			}
			if b[i] == ']' {
				return i + 1, nil
			}
			return 0, ErrMalformed
		}
	}
	j := i
	for j < len(b) {
		c := b[j]
		if c == ',' || c == '}' || c == ']' || c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			break
		}
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c == '-' || c == '+' || c == '.' || c == 'E') {
			return 0, ErrMalformed
		}
		j++
	}
	if j == i {
		return 0, ErrMalformed
	}
	switch tok := b[i:j]; string(tok) {
	case "true", "false", "null":
	default:
		if !validNumber(tok) {
			return 0, ErrMalformed
		}
	}
	return j, nil
}

// validNumber reports whether b is a JSON number: -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?.
// Anything else (a leading zero such as 00, a bare sign, 1., .5) is not JSON, and a line that
// carries it must be refused rather than passed on (encoding/json, and Claude Code, reject it).
func validNumber(b []byte) bool {
	i := 0
	if i < len(b) && b[i] == '-' {
		i++
	}
	digits := func() int {
		n := 0
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
			n++
		}
		return n
	}
	switch {
	case i < len(b) && b[i] == '0':
		i++
	case digits() == 0:
		return false
	}
	if i < len(b) && b[i] == '.' {
		i++
		if digits() == 0 {
			return false
		}
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if digits() == 0 {
			return false
		}
	}
	return i == len(b)
}

// eachField walks the object at b[i] and calls fn (if non-nil) for every member
// with the unescaped key and the raw span of the value. It returns the index
// just after the closing brace.
func eachField(b []byte, i, depth int, fn func(key []byte, vs, ve int) error) (int, error) {
	if depth > maxDepth {
		return 0, ErrMalformed
	}
	if i >= len(b) || b[i] != '{' {
		return 0, ErrMalformed
	}
	i = skipWS(b, i+1)
	if i < len(b) && b[i] == '}' {
		return i + 1, nil
	}
	for {
		i = skipWS(b, i)
		ke, err := scanString(b, i)
		if err != nil {
			return 0, err
		}
		key := b[i+1 : ke-1]
		if bytes.IndexByte(key, '\\') >= 0 {
			var s string
			if err := json.Unmarshal(b[i:ke], &s); err != nil {
				return 0, ErrMalformed
			}
			key = []byte(s)
		}
		i = skipWS(b, ke)
		if i >= len(b) || b[i] != ':' {
			return 0, ErrMalformed
		}
		i = skipWS(b, i+1)
		ve, err := scanValue(b, i, depth+1)
		if err != nil {
			return 0, err
		}
		if fn != nil {
			if err := fn(key, i, ve); err != nil {
				return 0, err
			}
		}
		i = skipWS(b, ve)
		if i >= len(b) {
			return 0, ErrMalformed
		}
		switch b[i] {
		case ',':
			i++
		case '}':
			return i + 1, nil
		default:
			return 0, ErrMalformed
		}
	}
}

func locate(b []byte) (*layout, error) {
	l := &layout{}
	i := skipWS(b, 0)
	end, err := eachField(b, i, 0, func(key []byte, vs, ve int) error {
		switch string(key) {
		case "from":
			if b[vs] != '"' {
				return ErrMalformed
			}
			l.from = append(l.from, span{vs, ve})
		case "msg_id":
			if b[vs] == '"' {
				l.msgID = span{vs, ve}
			} else {
				l.msgID = span{}
			}
		case "type":
			if b[vs] == '"' {
				l.typ = span{vs, ve}
			} else {
				l.typ = span{}
			}
		case "message":
			l.texts = l.texts[:0]
			if b[vs] != '{' {
				return nil
			}
			_, err := eachField(b, vs, 1, func(k2 []byte, cs, ce int) error {
				if string(k2) != "content" {
					return nil
				}
				l.texts = l.texts[:0]
				switch b[cs] {
				case '"':
					l.texts = append(l.texts, span{cs, ce})
				case '[':
					return eachElement(b, cs, func(es, ee int) error {
						if b[es] != '{' {
							return nil
						}
						var t span
						_, err := eachField(b, es, 3, func(k3 []byte, ts, te int) error {
							if string(k3) == "text" {
								if b[ts] == '"' {
									t = span{ts, te}
								} else {
									t = span{}
								}
							}
							return nil
						})
						if err != nil {
							return err
						}
						if t.e > 0 {
							l.texts = append(l.texts, t)
						}
						return nil
					})
				}
				return nil
			})
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if skipWS(b, end) != len(b) {
		return nil, ErrMalformed
	}
	return l, nil
}

func eachElement(b []byte, i int, fn func(s, e int) error) error {
	i = skipWS(b, i+1)
	if i < len(b) && b[i] == ']' {
		return nil
	}
	for {
		i = skipWS(b, i)
		e, err := scanValue(b, i, 3)
		if err != nil {
			return err
		}
		if err := fn(i, e); err != nil {
			return err
		}
		i = skipWS(b, e)
		if i >= len(b) {
			return ErrMalformed
		}
		if b[i] == ',' {
			i++
			continue
		}
		return nil // ']' (validated by scanValue of the whole array already)
	}
}

// decodeString decodes the raw JSON string b[s.s:s.e].
func decodeString(b []byte, s span) (string, error) {
	raw := b[s.s+1 : s.e-1]
	// Fast path only for plain valid UTF-8: invalid bytes become U+FFFD, as encoding/json
	// (and so Claude Code) reads them; returning them raw made two readers of one line disagree.
	if bytes.IndexByte(raw, '\\') < 0 && utf8.Valid(raw) {
		return string(raw), nil
	}
	var out string
	if err := json.Unmarshal(b[s.s:s.e], &out); err != nil {
		return "", ErrMalformed
	}
	return out, nil
}

// ---------------------------------------------------------------- tag

type attr struct {
	name   string
	vs, ve int // value span (inside the quotes), absolute indexes
}

type tag struct {
	attrs []attr
	gt    int // index of '>'
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }

// matchCh reports how many bytes of b[i:end] spell the ASCII character c: one byte in
// decoded text; in raw JSON text also the escapes \" (for '"') and \u00XX (any c).
// Zero means no match.
func matchCh(b []byte, i, end int, c byte, raw bool) int {
	if i >= end {
		return 0
	}
	if !raw {
		if b[i] == c {
			return 1
		}
		return 0
	}
	if b[i] == c && c != '"' {
		return 1
	}
	if b[i] != '\\' {
		return 0
	}
	if c == '"' && i+1 < end && b[i+1] == '"' {
		return 2
	}
	if i+6 <= end && b[i+1] == 'u' && b[i+2] == '0' && b[i+3] == '0' {
		const hex = "0123456789abcdef"
		hi, lo := hex[c>>4], hex[c&15]
		l := b[i+5]
		if l >= 'A' && l <= 'F' {
			l += 'a' - 'A'
		}
		h := b[i+4]
		if h >= 'A' && h <= 'F' {
			h += 'a' - 'A'
		}
		if h == hi && l == lo {
			return 6
		}
	}
	return 0
}

// skipSpace skips whitespace (in raw mode also the \n \r \t escapes).
func skipSpace(b []byte, i, end int, raw bool) int {
	for i < end {
		switch {
		case isSpace(b[i]):
			i++
		case raw && b[i] == '\\' && i+1 < end && (b[i+1] == 'n' || b[i+1] == 'r' || b[i+1] == 't'):
			i += 2
		default:
			return i
		}
	}
	return i
}

// findTag locates the opening tag within b[i:end]. raw selects JSON-escaped
// text (whitespace may be written \n, quotes \", '<' \u003c); otherwise b is
// decoded text. The tag must be the first thing in the text (leading whitespace
// allowed). t.gt is the index of the '>' (start of its spelling).
func findTag(b []byte, i, end int, raw bool) (tag, bool) {
	i = skipSpace(b, i, end, raw)
	n := matchCh(b, i, end, '<', raw)
	if n == 0 {
		return tag{}, false
	}
	i += n
	name := tagName[1:]
	if end-i < len(name) || string(b[i:i+len(name)]) != name {
		return tag{}, false
	}
	i += len(name)
	var t tag
	for {
		i = skipSpace(b, i, end, raw)
		if i >= end {
			return tag{}, false
		}
		if matchCh(b, i, end, '>', raw) > 0 {
			t.gt = i
			return t, true
		}
		ns := i
		for i < end && (b[i] >= 'a' && b[i] <= 'z' || b[i] >= 'A' && b[i] <= 'Z' || b[i] >= '0' && b[i] <= '9' || b[i] == '-' || b[i] == '_') {
			i++
		}
		if i == ns {
			return tag{}, false
		}
		an := string(b[ns:i])
		n := matchCh(b, i, end, '=', raw)
		if n == 0 {
			return tag{}, false
		}
		i += n
		n = matchCh(b, i, end, '"', raw)
		if n == 0 {
			return tag{}, false
		}
		i += n
		vs := i
		for {
			if i >= end {
				return tag{}, false
			}
			if n = matchCh(b, i, end, '"', raw); n > 0 {
				break
			}
			if raw && b[i] == '\\' {
				if i+1 < end && b[i+1] == 'u' {
					i += 6
				} else {
					i += 2
				}
			} else {
				i++
			}
		}
		t.attrs = append(t.attrs, attr{an, vs, i})
		i += n
	}
}

func (t tag) get(b []byte, name string) (vs, ve int, ok bool) {
	for _, a := range t.attrs {
		if a.name == name {
			return a.vs, a.ve, true
		}
	}
	return 0, 0, false
}

var attrUnescaperR = strings.NewReplacer("&quot;", `"`, "&lt;", "<", "&gt;", ">", "&amp;", "&")
var attrEscaperR = strings.NewReplacer("&", "&amp;", `"`, "&quot;", "<", "&lt;", ">", "&gt;")

// The replacers allocate even when nothing matches; most addresses and names have no
// special character, so test first.
type attrEsc struct{}

func (attrEsc) Replace(s string) string {
	if !strings.ContainsAny(s, "&\"<>") {
		return s
	}
	return attrEscaperR.Replace(s)
}

type attrUnesc struct{}

func (attrUnesc) Replace(s string) string {
	if strings.IndexByte(s, '&') < 0 {
		return s
	}
	return attrUnescaperR.Replace(s)
}

var attrEscaper, attrUnescaper = attrEsc{}, attrUnesc{}

// ---------------------------------------------------------------- Scan

// Scanned is a line that has been scanned once. The router needs the sender and the id to
// decide where the line goes and then needs the same line rewritten; Scan lets both steps
// share one pass over the bytes, which is the largest cost in the router's own work.
type Scanned struct {
	line []byte
	l    *layout
}

// Scan locates the fields of line without decoding the message text. It fails like Parse
// does on a line that is not a JSON object or has no top-level from. The line must not be
// modified while the Scanned is in use.
func Scan(line []byte) (*Scanned, error) {
	l, err := locate(line)
	if err != nil {
		return nil, err
	}
	if len(l.from) == 0 {
		return nil, ErrNoFrom
	}
	return &Scanned{line: line, l: l}, nil
}

// From is the top-level from (last occurrence wins, like JSON.parse).
func (s *Scanned) From() (string, error) { return decodeString(s.line, s.l.from[len(s.l.from)-1]) }

// MsgID is the top-level msg_id, "" when absent.
func (s *Scanned) MsgID() string {
	if s.l.msgID.e > 0 {
		id, _ := decodeString(s.line, s.l.msgID)
		return id
	}
	return ""
}

// RewriteFrom is the package-level RewriteFrom for the scanned line.
func (s *Scanned) RewriteFrom(newFrom, newName string) []byte {
	return rewrite(s.line, s.l, newFrom, newName)
}

// ---------------------------------------------------------------- Parse

// Parse extracts the fields the router needs. A line that is not a JSON object
// or has no top-level from is an error.
func Parse(line []byte) (Msg, error) {
	l, err := locate(line)
	if err != nil {
		return Msg{}, err
	}
	if len(l.from) == 0 {
		return Msg{}, ErrNoFrom
	}
	var m Msg
	if m.From, err = decodeString(line, l.from[len(l.from)-1]); err != nil {
		return Msg{}, err
	}
	if l.msgID.e > 0 {
		m.MsgID, _ = decodeString(line, l.msgID)
	}
	if l.typ.e > 0 {
		m.Type, _ = decodeString(line, l.typ)
	}
	for _, ts := range l.texts {
		text, err := decodeString(line, ts)
		if err != nil {
			return Msg{}, err
		}
		tb := []byte(text)
		t, ok := findTag(tb, 0, len(tb), false)
		if !ok {
			continue
		}
		m.Tagged = true
		if vs, ve, ok := t.get(tb, "from"); ok {
			m.TagFrom = attrUnescaper.Replace(string(tb[vs:ve]))
		}
		if vs, ve, ok := t.get(tb, "from-name"); ok {
			m.FromName = attrUnescaper.Replace(string(tb[vs:ve]))
		}
		body := text[t.gt+1:]
		if i := strings.LastIndex(body, closeTag); i >= 0 {
			body = body[:i]
		}
		m.Body = body
		break
	}
	return m, nil
}

// ---------------------------------------------------------------- Rewrite

type edit struct {
	s, e int
	rep  []byte
}

func appendJSONInner(dst []byte, s string) []byte {
	const hex = "0123456789abcdef"
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch {
			case c == '"' || c == '\\':
				dst = append(dst, '\\', c)
			case c == '\n':
				dst = append(dst, '\\', 'n')
			case c == '\r':
				dst = append(dst, '\\', 'r')
			case c == '\t':
				dst = append(dst, '\\', 't')
			case c < 0x20:
				dst = append(dst, '\\', 'u', '0', '0', hex[c>>4], hex[c&15])
			default:
				dst = append(dst, c)
			}
			i++
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && n == 1 {
			dst = append(dst, `\ufffd`...)
		} else {
			dst = append(dst, s[i:i+n]...)
		}
		i += n
	}
	return dst
}

func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	dst = appendJSONInner(dst, s)
	return append(dst, '"')
}

// RewriteFrom returns a copy of line in which every top-level "from" is
// newFrom and, in the first <cross-session-message> tag of the content, from=
// is newFrom and from-name= is newName. Duplicate top-level "from" members are
// all replaced so a forged earlier or later duplicate cannot survive. If the
// tag has no from-name and newName is non-empty it is added; if newName is
// empty an existing from-name is left alone. Nothing else is modified: the
// body, other keys, key order, escapes and whitespace are byte-identical.
func RewriteFrom(line []byte, newFrom, newName string) ([]byte, error) {
	l, err := locate(line)
	if err != nil {
		return nil, err
	}
	if len(l.from) == 0 {
		return nil, ErrNoFrom
	}
	return rewrite(line, l, newFrom, newName), nil
}

func rewrite(line []byte, l *layout, newFrom, newName string) []byte {
	edits := make([]edit, 0, 4)
	fromJSON := appendJSONString(make([]byte, 0, len(newFrom)+8), newFrom) // read-only, shared by every edit
	for _, s := range l.from {
		edits = append(edits, edit{s.s, s.e, fromJSON})
	}
	for _, ts := range l.texts {
		t, ok := findTag(line, ts.s+1, ts.e-1, true)
		if !ok {
			continue
		}
		ef := appendJSONInner(nil, attrEscaper.Replace(newFrom))
		if vs, ve, ok := t.get(line, "from"); ok {
			edits = append(edits, edit{vs, ve, ef})
		} else {
			edits = append(edits, edit{t.gt, t.gt, append(append([]byte(` from=\"`), ef...), '\\', '"')})
		}
		if vs, ve, ok := t.get(line, "from-name"); ok {
			if newName != "" {
				edits = append(edits, edit{vs, ve, appendJSONInner(nil, attrEscaper.Replace(newName))})
			}
		} else if newName != "" {
			rep := append([]byte(` from-name=\"`), appendJSONInner(nil, attrEscaper.Replace(newName))...)
			rep = append(rep, '\\', '"')
			edits = append(edits, edit{t.gt, t.gt, rep})
		}
		break
	}
	// insertion-sort by start (tiny slice); inserts at the same index keep order.
	for i := 1; i < len(edits); i++ {
		for j := i; j > 0 && edits[j].s < edits[j-1].s; j-- {
			edits[j], edits[j-1] = edits[j-1], edits[j]
		}
	}
	size := len(line)
	for _, e := range edits {
		size += len(e.rep) - (e.e - e.s)
	}
	out := make([]byte, 0, size+1) // +1: the router appends the newline without a copy
	pos := 0
	for _, e := range edits {
		out = append(out, line[pos:e.s]...)
		out = append(out, e.rep...)
		pos = e.e
	}
	out = append(out, line[pos:]...)
	return out
}

// ---------------------------------------------------------------- UUIDv7

var idState struct {
	sync.Mutex
	ms  uint64
	seq uint16
}

// NewMsgID returns a UUIDv7 (RFC 9562) string. IDs generated by one process are
// strictly increasing: a 12 bit counter in rand_a orders IDs within a millisecond.
func NewMsgID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	ms := uint64(time.Now().UnixMilli())
	idState.Lock()
	if ms <= idState.ms {
		ms = idState.ms
		idState.seq++
		if idState.seq > 0x0fff { // counter overflow: borrow the next millisecond
			ms++
			idState.seq = 0
		}
	} else {
		idState.seq = uint16(b[6])<<4&0x0f00 | uint16(b[7])&0x00ff>>1 // random start, leaves headroom
	}
	idState.ms = ms
	seq := idState.seq
	idState.Unlock()

	b[0], b[1], b[2], b[3], b[4], b[5] = byte(ms>>40), byte(ms>>32), byte(ms>>24), byte(ms>>16), byte(ms>>8), byte(ms)
	b[6] = 0x70 | byte(seq>>8)
	b[7] = byte(seq)
	b[8] = 0x80 | b[8]&0x3f
	const hex = "0123456789abcdef"
	var out [36]byte
	j := 0
	for i, c := range b {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			out[j] = '-'
			j++
		}
		out[j], out[j+1] = hex[c>>4], hex[c&15]
		j += 2
	}
	return string(out[:])
}
