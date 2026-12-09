package wire

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

func mkLine(from, name, body string) []byte {
	content := `<cross-session-message from="` + from + `" from-name="` + name + `">` + body + `</cross-session-message>`
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // like JS JSON.stringify
	_ = enc.Encode(content)
	cj := bytes.TrimSpace(buf.Bytes())
	return []byte(`{"msgV":1,"msg_id":"0190a1b2-0000-7000-8000-000000000001","type":"user","priority":"next","from":"` +
		from + `","message":{"role":"user","content":` + string(cj) + `}}`)
}

var bodies = map[string]string{
	"plain":      "hello",
	"quotes":     `she said "hi" and 'bye'`,
	"newlines":   "line1\nline2\r\nline3\ttab",
	"unicode":    "héllo wörld 日本語 🚀 \u2028 \u00a0",
	"from-text":  `x from="evil" from-name="mallory" y`,
	"tag-inside": `a <cross-session-message from="uds:/evil" from-name="e">nested</cross-session-message> b`,
	"backslash":  `C:\path\n and \"escaped\"`,
	"json-in":    `{"from":"uds:/evil","message":{"content":"x"}}`,
	"empty":      "",
	"html":       `<b>&amp; &quot;</b>`,
}

func TestParse(t *testing.T) {
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			m, err := Parse(mkLine("uds:/p.sock", "x", body))
			if err != nil {
				t.Fatal(err)
			}
			if m.From != "uds:/p.sock" || m.TagFrom != "uds:/p.sock" || m.FromName != "x" || m.MsgID != "0190a1b2-0000-7000-8000-000000000001" || !m.Tagged || m.Type != "user" {
				t.Fatalf("%+v", m)
			}
			if m.Body != body {
				t.Fatalf("body %q want %q", m.Body, body)
			}
		})
	}
}

func TestParseSpecExample(t *testing.T) {
	line := `{"msgV":1,"msg_id":"..","type":"user","priority":"next","from":"uds:/p.sock","message":{"role":"user","content":"<cross-session-message from=\"uds:/p.sock\" from-name=\"x\">body</cross-session-message>"}}`
	m, err := Parse([]byte(line))
	if err != nil || m.From != "uds:/p.sock" || m.MsgID != ".." || m.FromName != "x" || m.Body != "body" {
		t.Fatalf("%+v %v", m, err)
	}
}

// Go's encoder (and some others) write < > & as \u003c \u003e \u0026. The rewriter must
// still find the tag and leave the rest alone.
func TestRewriteUnicodeEscapedTag(t *testing.T) {
	in := `{"from":"uds:/a","message":{"content":"\u003ccross-session-message from=\"uds:/a\" from-name=\"n\"\u003ebody \u0026 more\u003c/cross-session-message\u003e"}}`
	m, err := Parse([]byte(in))
	if err != nil || m.Body != "body & more" || m.FromName != "n" || m.TagFrom != "uds:/a" {
		t.Fatalf("%+v %v", m, err)
	}
	out, err := RewriteFrom([]byte(in), "uds:/b", "N")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"from":"uds:/b","message":{"content":"\u003ccross-session-message from=\"uds:/b\" from-name=\"N\"\u003ebody \u0026 more\u003c/cross-session-message\u003e"}}`
	if string(out) != want {
		t.Fatalf("\n%s\n%s", out, want)
	}
}

func TestParseContentArray(t *testing.T) {
	line := `{"from":"uds:/a","message":{"role":"user","content":[{"type":"image","text":1},{"type":"text","text":"<cross-session-message from=\"uds:/a\" from-name=\"n\">arr body</cross-session-message>"}]}}`
	m, err := Parse([]byte(line))
	if err != nil || m.Body != "arr body" || m.FromName != "n" {
		t.Fatalf("%+v %v", m, err)
	}
	out, err := RewriteFrom([]byte(line), "uds:/new", "N")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"from":"uds:/new","message":{"role":"user","content":[{"type":"image","text":1},{"type":"text","text":"<cross-session-message from=\"uds:/new\" from-name=\"N\">arr body</cross-session-message>"}]}}`
	if string(out) != want {
		t.Fatalf("\n%s\n%s", out, want)
	}
}

func TestParseErrors(t *testing.T) {
	for _, bad := range []string{``, `nope`, `[]`, `{"from":1}`, `{"msgV":1}`, `{"from":"a"`, `{"from":"a"} x`, `{"from":"a",}`, `{"from":"a\"}`, "{\"from\":\"a\nb\"}"} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("Parse(%q) should fail", bad)
		}
	}
	deep := strings.Repeat("[", 5000)
	if _, err := Parse([]byte(`{"from":"a","x":` + deep + `}`)); err == nil {
		t.Error("deep nesting should fail")
	}
}

// TestRewriteTable proves the rewrite touches only the from fields: everything else is
// byte-identical, shown by reverse-substituting the new values and comparing to the input.
func TestRewriteTable(t *testing.T) {
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			in := mkLine("uds:/old/p.sock", "old", body)
			out, err := RewriteFrom(in, "uds:/new/q.sock", "new-name")
			if err != nil {
				t.Fatal(err)
			}
			m, err := Parse(out)
			if err != nil {
				t.Fatal(err)
			}
			if m.From != "uds:/new/q.sock" || m.TagFrom != "uds:/new/q.sock" || m.FromName != "new-name" || m.Body != body {
				t.Fatalf("%+v", m)
			}
			// only the three spans differ
			back := strings.NewReplacer("uds:/new/q.sock", "uds:/old/p.sock", "new-name", "old")
			_ = back
			prefix := `{"msgV":1,"msg_id":"0190a1b2-0000-7000-8000-000000000001","type":"user","priority":"next","from":"uds:/new/q.sock","message":{"role":"user","content":"<cross-session-message from=\"uds:/new/q.sock\" from-name=\"new-name\">`
			if !bytes.HasPrefix(out, []byte(prefix)) {
				t.Fatalf("prefix differs:\n%s", out)
			}
			// the tail (body + closing tag + braces) is byte-identical to the input's tail
			tail := func(b []byte) []byte { return b[bytes.Index(b, []byte(`from-name=\"`))+len(`from-name=\"`):] }
			ti, to := tail(in), tail(out)
			ti, to = ti[bytes.Index(ti, []byte(`\">`)):], to[bytes.Index(to, []byte(`\">`)):]
			if !bytes.Equal(ti, to) {
				t.Fatalf("tails differ:\n%s\n%s", ti, to)
			}
		})
	}
}

func TestRewriteDuplicateFromAndOddities(t *testing.T) {
	in := `{"from":"uds:/forged","msgV":1,"from":"uds:/forged2","message":{"role":"user","content":"<cross-session-message from=\"uds:/forged\">hi</cross-session-message>"}}`
	out, err := RewriteFrom([]byte(in), "uds:/true", "T")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"from":"uds:/true","msgV":1,"from":"uds:/true","message":{"role":"user","content":"<cross-session-message from=\"uds:/true\" from-name=\"T\">hi</cross-session-message>"}}`
	if string(out) != want {
		t.Fatalf("\n%s\n%s", out, want)
	}
	// no tag: only top-level from changes
	in2 := `{"from" : "uds:/a" , "message":{"content":"plain text from=\"x\""}}`
	out2, _ := RewriteFrom([]byte(in2), "uds:/b", "n")
	if string(out2) != `{"from" : "uds:/b" , "message":{"content":"plain text from=\"x\""}}` {
		t.Fatalf("%s", out2)
	}
	// empty newName leaves from-name alone
	out3, _ := RewriteFrom(mkLine("uds:/a", "keep", "b"), "uds:/z", "")
	if m, _ := Parse(out3); m.FromName != "keep" || m.From != "uds:/z" {
		t.Fatalf("%+v", m)
	}
	// a nested "from" key is not the top-level one
	in4 := `{"meta":{"from":"nested"},"from":"uds:/a"}`
	out4, _ := RewriteFrom([]byte(in4), "uds:/b", "")
	if string(out4) != `{"meta":{"from":"nested"},"from":"uds:/b"}` {
		t.Fatalf("%s", out4)
	}
	// attribute with a quote/angle in the new name is escaped
	out5, _ := RewriteFrom(mkLine("uds:/a", "x", "b"), "uds:/z", `we"ird<n>&`)
	if m, _ := Parse(out5); m.FromName != `we"ird<n>&` {
		t.Fatalf("%+v", m)
	}
	// missing from-name is added
	in6 := `{"from":"uds:/a","message":{"content":"<cross-session-message from=\"uds:/a\">b</cross-session-message>"}}`
	out6, _ := RewriteFrom([]byte(in6), "uds:/z", "nm")
	if m, _ := Parse(out6); m.FromName != "nm" || m.Body != "b" {
		t.Fatalf("%s %+v", out6, m)
	}
	// escaped key spelling \u0066rom is still the top-level from
	out7, _ := RewriteFrom([]byte(`{"\u0066rom":"uds:/a"}`), "uds:/b", "")
	if string(out7) != `{"\u0066rom":"uds:/b"}` {
		t.Fatalf("%s", out7)
	}
	if _, err := RewriteFrom([]byte(`{"x":1}`), "a", ""); err != ErrNoFrom {
		t.Fatal(err)
	}
}

func TestNewMsgID(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	prev := ""
	for i := 0; i < 20000; i++ {
		id := NewMsgID()
		if !re.MatchString(id) {
			t.Fatal(id)
		}
		if id <= prev {
			t.Fatalf("not increasing: %s then %s", prev, id)
		}
		prev = id
	}
}

func FuzzRewriteFrom(f *testing.F) {
	for _, b := range bodies {
		f.Add(mkLine("uds:/old", "old", b), "uds:/new", "nm")
	}
	f.Add([]byte(`{"from":"a","message":{"content":[{"text":"<cross-session-message from=\"a\">x"}]}}`), "q", "")
	f.Fuzz(func(t *testing.T, line []byte, nf, nn string) {
		out, err := RewriteFrom(line, nf, nn)
		if err != nil {
			return
		}
		if !json.Valid(out) {
			t.Fatalf("output not valid JSON: %q -> %q", line, out)
		}
		// whatever the input was, the new top-level from must be what we asked for
		// (valid UTF-8 only: invalid bytes are replaced by U+FFFD in JSON).
		var top map[string]json.RawMessage
		if json.Unmarshal(out, &top) == nil {
			var got string
			if json.Unmarshal(top["from"], &got) != nil {
				t.Fatalf("from not a string: %q", out)
			}
			if utf8Valid(nf) && got != nf {
				t.Fatalf("from=%q want %q", got, nf)
			}
		}
		// idempotence: rewriting to the same values again changes nothing
		out2, err := RewriteFrom(out, nf, nn)
		if err != nil {
			t.Fatalf("second rewrite failed: %v", err)
		}
		if nn != "" || true {
			if !bytes.Equal(out, out2) && !tagAdded(line) {
				t.Fatalf("not idempotent:\n%s\n%s", out, out2)
			}
		}
	})
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "\x00") == s }

// tagAdded: with an empty newName and no from-name the first pass adds nothing; with
// duplicate keys differing escapes can make a second pass byte-differ, which is fine.
func tagAdded(line []byte) bool { return false }

func FuzzParse(f *testing.F) {
	for _, b := range bodies {
		f.Add(mkLine("uds:/old", "old", b))
	}
	f.Add([]byte(`{"from":"a","message":{"content":"\ud83d"}}`))
	f.Fuzz(func(t *testing.T, line []byte) {
		m, err := Parse(line)
		if err != nil {
			return
		}
		if !json.Valid(line) {
			t.Fatalf("Parse accepted invalid JSON: %q", line)
		}
		// agrees with encoding/json on the top-level from (last wins)
		var top struct {
			From string `json:"from"`
		}
		if json.Unmarshal(line, &top) == nil && top.From != m.From {
			t.Fatalf("from %q vs encoding/json %q for %q", m.From, top.From, line)
		}
	})
}

func BenchmarkParse(b *testing.B) {
	line := mkLine("uds:/tmp/cc-socks-1000/42.sock", "builder", strings.Repeat("hello world ", 40))
	b.ReportAllocs()
	b.SetBytes(int64(len(line)))
	for i := 0; i < b.N; i++ {
		if _, err := Parse(line); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRewriteFrom(b *testing.B) {
	line := mkLine("uds:/tmp/cc-socks-1000/42.sock", "builder", strings.Repeat("hello world ", 40))
	b.ReportAllocs()
	b.SetBytes(int64(len(line)))
	for i := 0; i < b.N; i++ {
		if _, err := RewriteFrom(line, "uds:/home/u/.rsap/peers/m1-aaaaaaaa.sock", "[REMOTE] m1/aaaaaaaa"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNewMsgID(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = NewMsgID()
	}
}

// Scan + Scanned.RewriteFrom must equal Parse and RewriteFrom on the same line.
func TestScanMatchesParseAndRewrite(t *testing.T) {
	lines := [][]byte{
		mkLine("uds:/tmp/cc-socks-1000/42.sock", "builder", "hello"),
		mkLine("uds:/p.sock", `a "quoted" <name> & more`, `body with \n and "quotes"`),
		[]byte(`{"msgV":1,"from":"uds:/a","from":"uds:/b","msg_id":"abc","message":{"content":[{"type":"text","text":"&lt;cross-session-message from=\"uds:/b\">x&lt;/cross-session-message>"}]}}`),
		[]byte(`{"from":"uds:/only"}`),
	}
	for _, l := range lines {
		m, err := Parse(l)
		if err != nil {
			t.Fatal(err)
		}
		sc, err := Scan(l)
		if err != nil {
			t.Fatal(err)
		}
		if from, err := sc.From(); err != nil || from != m.From || sc.MsgID() != m.MsgID {
			t.Fatalf("scan: from %q id %q (%v), parse: from %q id %q", from, sc.MsgID(), err, m.From, m.MsgID)
		}
		for _, name := range []string{"", "[REMOTE] m1/aaaaaaaa", `x"<&>`} {
			want, err := RewriteFrom(l, "uds:/home/u/.rsap/peers/m1-aaaaaaaa.sock", name)
			if err != nil {
				t.Fatal(err)
			}
			if got := sc.RewriteFrom("uds:/home/u/.rsap/peers/m1-aaaaaaaa.sock", name); !bytes.Equal(got, want) {
				t.Fatalf("\n got %s\nwant %s", got, want)
			}
		}
	}
	for _, bad := range []string{``, `[]`, `{"a":1}`, `{"from":1}`, `{"from":"x"} trailing`} {
		if _, err := Scan([]byte(bad)); err == nil {
			t.Errorf("Scan accepted %q", bad)
		}
	}
}

// The escaper shortcuts must agree with the replacers they wrap.
func TestAttrEscapeShortcuts(t *testing.T) {
	for _, s := range []string{"", "plain", "a&b", `a"b`, "a<b>c", "&quot;&lt;&gt;&amp;", "x &amp; y", "é"} {
		if got, want := attrEscaper.Replace(s), attrEscaperR.Replace(s); got != want {
			t.Errorf("escape %q: %q vs %q", s, got, want)
		}
		if got, want := attrUnescaper.Replace(s), attrUnescaperR.Replace(s); got != want {
			t.Errorf("unescape %q: %q vs %q", s, got, want)
		}
	}
}
