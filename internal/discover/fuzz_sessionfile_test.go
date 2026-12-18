package discover

import (
	"os"
	"strings"
	"testing"
)

// FuzzParseSessionFile: ~/.claude/sessions/<pid>.json is written by another program, so its parser
// never panics, and an accepted file has the pid of its name and an 8-hex short id.
func FuzzParseSessionFile(f *testing.F) {
	if b, err := os.ReadFile("golden/session-interactive-2.1.336.json"); err == nil {
		f.Add(b, 4242)
	}
	for _, s := range []string{
		`{"pid":1,"sessionId":"0123ABCD-0000-0000-0000-000000000000","procStart":123}`, `{"pid":1,"sessionId":"0123abc"}`,
		`{"pid":1,"sessionId":"zzzzzzzz"}`, `{"pid":-1}`, `{"pid":1,"sessionId":"----0123abcd"}`, `{"pid":1,"procStart":null,"sessionId":"aaaaaaaa"}`,
		`{"pid":1e3,"sessionId":"aaaaaaaa"}`, `null`, ``, `{"pid":1,"sessionId":"aaaaaaaa","procStart":{"x":1}}`,
	} {
		f.Add([]byte(s), 1)
	}
	f.Fuzz(func(t *testing.T, b []byte, pid int) {
		s, err := parseSessionFile(b, pid)
		if err != nil {
			return
		}
		if s.PID != pid || pid <= 0 {
			t.Fatalf("accepted pid %d for file %d", s.PID, pid)
		}
		if len(s.short) != 8 || strings.Trim(s.short, "0123456789abcdef") != "" {
			t.Fatalf("short id %q is not 8 lowercase hex", s.short)
		}
		if !strings.HasPrefix(strings.ReplaceAll(s.SessionID, "-", ""), s.short) {
			t.Fatalf("short %q is not the start of %q", s.short, s.SessionID)
		}
	})
}
