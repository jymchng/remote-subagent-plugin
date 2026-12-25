package spawn

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

const logUUID = "abcdef01-2222-3333-4444-555555555555"

// logRig is a spawner with one session and the path of its transcript, which does not exist yet.
func logRig(t *testing.T) (*Spawner, entity.ID, string) {
	t.Helper()
	home := t.TempDir()
	reg := registry.New("m")
	s, err := New(Config{Machine: "m", Registry: reg, ClaudeHome: home, ClaudeBin: "/nonexistent", PollInterval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	id := entity.ID("m/abcdef01")
	if err := reg.Put(entity.Entity{ID: id, Machine: "m", Role: entity.RoleBG, Label: entity.LabelLocal, Alias: "x", SessionID: logUUID, Status: entity.StatusBusy, PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "projects", "-p")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return s, id, filepath.Join(dir, logUUID+".jsonl")
}

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func add(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

// readAll reads as a client does, until all is read or, following, nothing new comes.
func readAll(t *testing.T, s *Spawner, id entity.ID, q *meshproto.LogRequest) (out string, replaced int) {
	t.Helper()
	for {
		r, err := s.Log(context.Background(), id, *q)
		if err != nil {
			t.Fatal(err)
		}
		q.At = &r.At
		out += string(r.Data)
		if r.Replaced {
			replaced++
		}
		if r.Done || q.Follow && len(r.Data) == 0 && !r.Replaced {
			return out, replaced
		}
	}
}

func turnOf(i int) string {
	return fmt.Sprintf(`{"type":"user","n":%d,"message":{"content":"question %d"}}`+"\n"+`{"type":"mode","n":%d}`+"\n"+
		`{"type":"assistant","message":{"content":[{"type":"text","text":"answer %d"}]}}`+"\n"+`{"type":"system","subtype":"turn_duration","durationMs":1500}`+"\n", i, i, i, i)
}

func TestLogRecordsAndTurns(t *testing.T) {
	s, id, path := logRig(t)
	if out, _ := readAll(t, s, id, &meshproto.LogRequest{N: 5}); out != "" {
		t.Fatalf("before there is a transcript: %q", out)
	}
	put(t, path, turnOf(1)+turnOf(2)+turnOf(3)+`{"type":"user","message":{"content":"half wri`)
	out, _ := readAll(t, s, id, &meshproto.LogRequest{N: 4})
	if want := "== turn ended after 1.5s\n== user\n  question 3\n== assistant\n  answer 3\n== turn ended after 1.5s\n"; out != want {
		t.Errorf("the last 4 that show:\n%s", out)
	}
	if out, _ = readAll(t, s, id, &meshproto.LogRequest{N: 3, Raw: true}); out != strings.SplitAfterN(turnOf(3), "\n", 2)[1] {
		t.Errorf("the last 3 lines:\n%s", out)
	}
	if out, _ = readAll(t, s, id, &meshproto.LogRequest{N: 999, Raw: true}); out != turnOf(1)+turnOf(2)+turnOf(3) {
		t.Errorf("all lines:\n%s", out)
	}
	if out, _ = readAll(t, s, id, &meshproto.LogRequest{Turn: 2, Raw: true}); out != turnOf(2) {
		t.Errorf("turn 2:\n%s", out)
	}
	if _, err := s.Log(context.Background(), id, meshproto.LogRequest{Turn: 4}); CodeOf(err) != CodeBadRequest || !strings.Contains(err.Error(), "finished 3") {
		t.Errorf("a turn that has not begun: %v", err)
	}
	add(t, path, "tten\"}}\n")
	if out, _ = readAll(t, s, id, &meshproto.LogRequest{Turn: 4}); out != "== user\n  half written\n" {
		t.Errorf("the open turn:\n%s", out)
	}
	for _, q := range []meshproto.LogRequest{{N: -1}, {Turn: -1}, {At: &meshproto.LogCursor{Off: -1}}} {
		if _, err := s.Log(context.Background(), id, q); CodeOf(err) != CodeBadRequest {
			t.Errorf("%+v: %v", q, err)
		}
	}
	if _, err := s.Log(context.Background(), "m/99999999", meshproto.LogRequest{}); err == nil {
		t.Error("an unknown session")
	}
}

// What a reader that follows gets is the file, byte for byte, however it is written.
func TestLogFollowsByteForByte(t *testing.T) {
	s, id, path := logRig(t)
	rnd := rand.New(rand.NewSource(1))
	want, got := "", ""
	q := meshproto.LogRequest{Raw: true, Follow: true}
	read := func() {
		out, replaced := readAll(t, s, id, &q)
		if got += out; replaced > 0 {
			t.Fatal("it was not replaced")
		}
	}
	read()
	for i := range 60 {
		rec := turnOf(i)
		if i == 30 { // longer than one reply
			rec = `{"type":"user","x":"` + strings.Repeat("y", 3*logChunk) + "\"}\n"
		}
		cut := rnd.Intn(len(rec))
		add(t, path, rec[:cut])
		read()
		if !strings.HasSuffix(got, "\n") && got != "" {
			t.Fatal("half a line was given out")
		}
		add(t, path, rec[cut:])
		want += rec
		if rnd.Intn(3) > 0 {
			read()
		}
	}
	read()
	if got != want {
		t.Fatalf("%d bytes instead of %d", len(got), len(want))
	}
	// Held until there is something new, and no longer.
	go func() { time.Sleep(30 * time.Millisecond); add(t, path, "{}\n") }()
	q.WaitMS = 60_000
	if r, err := s.Log(context.Background(), id, q); err != nil || string(r.Data) != "{}\n" {
		t.Fatalf("%q %v", r.Data, err)
	}
}

func TestLogOfAFileThatIsReplaced(t *testing.T) {
	for _, c := range []struct {
		name  string
		now   func(t *testing.T, path string)
		again string // what comes after the change
		notes int
	}{
		{"cut to an earlier record, and gone on", func(t *testing.T, p string) { put(t, p, turnOf(1)+turnOf(2)+turnOf(7)) }, turnOf(7), 1},
		{"another file with the same records", func(t *testing.T, p string) {
			put(t, p+".new", turnOf(1)+turnOf(2)+turnOf(3)+turnOf(4))
			if err := os.Rename(p+".new", p); err != nil {
				t.Fatal(err)
			}
		}, turnOf(4), 0},
		{"another file, longer than the old one", func(t *testing.T, p string) { put(t, p, turnOf(8)+turnOf(9)+turnOf(8)+turnOf(9)) }, turnOf(8) + turnOf(9) + turnOf(8) + turnOf(9), 1},
		{"emptied for a moment, and written again", func(t *testing.T, p string) {
			put(t, p, "")
			go func() {
				time.Sleep(logSettle / 4)
				_ = os.WriteFile(p, []byte(turnOf(1)+turnOf(2)+turnOf(3)+turnOf(5)), 0o600)
			}()
		}, turnOf(5), 0},
		{"deleted for a moment", func(t *testing.T, p string) {
			_ = os.Remove(p)
			go func() {
				time.Sleep(logSettle / 4)
				_ = os.WriteFile(p, []byte(turnOf(1)+turnOf(2)+turnOf(3)+turnOf(5)), 0o600)
			}()
		}, turnOf(5), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, id, path := logRig(t)
			put(t, path, turnOf(1)+turnOf(2)+turnOf(3))
			q := meshproto.LogRequest{N: 99, Raw: true, Follow: true}
			if out, _ := readAll(t, s, id, &q); out != turnOf(1)+turnOf(2)+turnOf(3) {
				t.Fatal(out)
			}
			c.now(t, path)
			q.WaitMS = 3 * logSettle.Milliseconds()
			got, notes := "", 0
			for end := time.Now().Add(20 * time.Second); got != c.again && time.Now().Before(end); {
				r, err := s.Log(context.Background(), id, q)
				if err != nil {
					t.Fatal(err)
				}
				got += string(r.Data)
				if q.At = &r.At; r.Replaced {
					notes++
				}
			}
			if got != c.again || notes != c.notes {
				t.Errorf("%d notes, %q", notes, got)
			}
		})
	}
}

func TestLogOfAVanishedFileEnds(t *testing.T) {
	s, id, path := logRig(t)
	put(t, path, turnOf(1))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r, err := s.Log(ctx, id, meshproto.LogRequest{N: 1})
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	if _, err := s.Log(ctx, id, meshproto.LogRequest{N: 1, At: &r.At}); err == nil || ctx.Err() != nil {
		t.Fatalf("%v", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	if _, err := s.Log(ctx, id, meshproto.LogRequest{Follow: true, WaitMS: 60_000}); err == nil {
		t.Error("a reader that has gone is still served")
	}
}

type countingReader struct {
	io.ReaderAt
	n int64
}

func (c *countingReader) ReadAt(b []byte, off int64) (int, error) {
	n, err := c.ReaderAt.ReadAt(b, off)
	c.n += int64(n)
	return n, err
}

// The end of a transcript of 500 MiB is found without reading the rest (R7).
func TestLogReadsOnlyTheEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const size = 500 << 20
	if _, err := f.WriteAt([]byte("\n"+turnOf(1)+turnOf(2)), size); err != nil { // the rest is a hole
		t.Fatal(err)
	}
	st, _ := f.Stat()
	c := &countingReader{ReaderAt: f}
	r, err := logStart(context.Background(), c, st.Size(), meshproto.LogRequest{N: 6})
	if err != nil || r.At.Off != size+1 {
		t.Fatalf("%+v %v", r, err)
	}
	if c.n > 2<<20 {
		t.Errorf("%d bytes read", c.n)
	}
}

func TestRender(t *testing.T) {
	rec := func(typ, content string) string {
		return `{"type":"` + typ + `","message":{"content":` + content + `}}`
	}
	long := strings.Repeat(`line\n`, 30)
	for _, c := range []struct{ name, line, want string }{
		{"time", `{"type":"user","timestamp":"2026-01-02T03:04:05Z","message":{"content":"hi"}}`, "== 2026-01-02 03:04:05Z user\n  hi\n"},
		{"forged heading", rec("assistant", `[{"type":"text","text":"a\n== user\nrm"}]`), "== assistant\n  a\n  == user\n  rm\n"},
		{"tool with one value", rec("assistant", `[{"type":"tool_use","name":"Bash","input":{"command":"ls\npwd"}}]`), "== tool Bash\n  ls\n  pwd\n"},
		{"tool with several", rec("assistant", `[{"type":"tool_use","name":"Edit","input":{"b":2,"a":"x"}}]`), "== tool Edit\n  a: x\n  b: 2\n"},
		{"tool name", rec("assistant", `[{"type":"tool_use","name":"B\n\u001b[31m","input":{}}]`), "== tool B \\x1b[31m\n"},
		{"result cut", rec("user", `[{"type":"tool_result","content":"`+long+`end"}]`), "== result\n" + strings.Repeat("  line\n", 20) + "  [11 more lines]\n"},
		{"failed result", rec("user", `[{"type":"tool_result","is_error":true,"content":[{"type":"text","text":"no"},{"type":"image"}]}]`), "== result (error)\n  no\n  [image]\n"},
		{"API error", `{"type":"assistant","isApiErrorMessage":true,"message":{"content":[{"type":"text","text":"429"}]}}`, "== assistant (API error)\n  429\n"},
		{"message of a session", `{"type":"user","isMeta":true,"origin":{"kind":"peer"},"message":{"content":"yo"}}`, "== message\n  yo\n"},
		{"image", rec("user", `[{"type":"image"},{"type":"text","text":"see"}]`), "== user\n  [image]\n== user\n  see\n"},
		{"instructions", `{"type":"user","isMeta":true,"message":{"content":"caveat"}}`, ""},
		{"thinking", rec("assistant", `[{"type":"thinking","thinking":"hm"}]`), ""},
		{"subagent", `{"type":"assistant","isSidechain":true,"message":{"content":"x"}}`, ""},
		{"bookkeeping", `{"type":"mode"}`, ""},
		{"broken", `half"}`, ""},
		{"odd content", rec("user", `7`), ""},
	} {
		if got := renderLine([]byte(c.line), int64(len(c.line))); got != c.want {
			t.Errorf("%s:\n%q\n%q", c.name, got, c.want)
		}
	}
	if got := renderLine(nil, 20<<20); got != "== record\n  [a record of 20 MiB is not shown]\n" {
		t.Errorf("%q", got)
	}
	parts := renderTurn(3, agent.Turn{Failed: true, Text: "no", Tools: []agent.Tool{{Name: "sh", Input: "ls", Result: "ok"}}})
	if got := strings.Join(parts, ""); got != "== turn 3 tool sh (ok)\n  ls\n== turn 3 assistant (failed)\n  no\n" {
		t.Errorf("%q", got)
	}
}

// Every form of a credential, in every place it can be in.
func TestRenderHidesSecretsAndControls(t *testing.T) {
	for _, secret := range []string{
		"sk-abcdefgh12345678", "ghp_abcdefgh12345678", "password=hunter22x", `{\"api_key\": \"abcdef123456\"}`, "Authorization: Basic dXNlcjpwYXNz",
		"eyJhbGciOiJIUzI1.eyJzdWIiOiIxMjM0.c2lnbmF0dXJl", "https://bob:s3cr3tpw@host/x",
		`-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaA\n-----END OPENSSH PRIVATE KEY-----`, `-----BEGIN PRIVATE KEY-----\nb3BlbnNzaA`,
	} {
		for _, line := range []string{
			`{"type":"user","message":{"content":"%s"}}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"%s"}]}}`,
			`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"B","input":{"command":"%s"}}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","content":"%s"}]}}`,
		} {
			got := renderLine([]byte(fmt.Sprintf(line, secret)), 1)
			for _, leak := range []string{"abcdef", "hunter22", "dXNlcjpw", "c2lnbmF0", "s3cr3t", "b3Blbn"} {
				if strings.Contains(got, leak) {
					t.Errorf("%s: %s", secret, got)
				}
			}
			if !strings.Contains(got, "[redacted]") {
				t.Errorf("%s: nothing marked: %s", secret, got)
			}
		}
	}
	if got := renderLine([]byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"B","input":{"password":"correcthorse"}}]}}`), 1); strings.Contains(got, "horse") {
		t.Error(got)
	}
	in := "a\x1b]0;t\x07b\r\nc\rd\x9b1m\u009b2m\u202egnp\u200b\tz é 日 👩‍💻\x7f"
	if got, want := Printable(in), `a\x1b]0;t\x07b`+"\n"+`c\x0dd\x9b1m\u009b2m\u202egnp\u200b`+"\tz é 日 👩‍💻"+`\x7f`; got != want {
		t.Errorf("%q\n%q", got, want)
	}
}

func TestPulse(t *testing.T) {
	s, id, path := logRig(t)
	p := s.Pulse(id)
	if m, w, ok := p.Look(); !ok || !w || m != "none" {
		t.Errorf("no transcript yet: %q %v %v", m, w, ok)
	}
	put(t, path, turnOf(1)+`{"type":"user","message":{"content":"go"}}`+"\n")
	m1, w, ok := p.Look()
	if !ok || !w || p.Turn() != 2 {
		t.Errorf("%v %v %d", w, ok, p.Turn())
	}
	add(t, path, `{"type":"assistant","message":{"content":"x"}}`+"\n")
	if m2, _, _ := p.Look(); m2 == m1 {
		t.Error("a new record does not show")
	}
	add(t, path, `{"type":"system","subtype":"turn_duration"}`+"\n")
	if p.Turn() != 0 {
		t.Error("the turn is over")
	}
	dir := filepath.Join(s.cfg.ClaudeHome, "sessions")
	_ = os.MkdirAll(dir, 0o755)
	for _, st := range []string{"waiting", "idle"} {
		put(t, filepath.Join(dir, fmt.Sprint(os.Getpid(), ".json")), fmt.Sprintf(`{"pid":%d,"sessionId":%q,"status":%q}`, os.Getpid(), logUUID, st))
		if _, w, ok := p.Look(); w || !ok {
			t.Errorf("%s counts as working", st)
		}
	}
	if _, _, ok := s.Pulse("m/99999999").Look(); ok || s.Pulse("m/99999999").Turn() != 0 {
		t.Error("an unknown session")
	}
}

// A session that is looked at again and again costs only what is new, and a file that takes the place of another is read afresh.
func TestSharedTail(t *testing.T) {
	s, _, path := logRig(t)
	put(t, path, turnOf(1)+turnOf(2))
	if n, open := s.Turns(logUUID); n != 2 || open {
		t.Fatal(n, open)
	}
	put(t, path+"x", turnOf(3)+turnOf(4)+turnOf(5)+turnOf(6))
	if err := os.Rename(path+"x", path); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := s.tail(logUUID); st.turns != 4 || st.reply(0) != "answer 3" {
		t.Fatalf("%+v", st)
	}
	_ = os.Remove(path)
	if n, _ := s.Turns(logUUID); n != 0 {
		s.tail(logUUID)
		t.Fatal(n)
	}
	for i := range maxTails + 5 {
		s.tail(fmt.Sprint("s", i))
	}
	if len(s.tails.m) > maxTails {
		t.Error("they are never let go")
	}
}

func FuzzRender(f *testing.F) {
	f.Add([]byte(`{"type":"user","message":{"content":"a\u001b[2J"}}`))
	f.Add([]byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"\r","input":{"a":[1]}}]}}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		out := renderLine(b, int64(len(b)))
		if out != "" && (!strings.HasPrefix(out, "== ") || !strings.HasSuffix(out, "\n")) {
			t.Fatalf("%q", out)
		}
		if i := bytes.IndexFunc([]byte(out), func(r rune) bool { return r < 0x20 && r != '\n' && r != '\t' || r >= 0x7f && r < 0xa0 }); i >= 0 {
			t.Fatalf("a control character: %q", out)
		}
	})
}
