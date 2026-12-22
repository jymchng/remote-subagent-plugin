package wire

import (
	"encoding/json"
	"strings"
	"testing"
)

func msgLine(t *testing.T, from, name, id, body string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"msgV": 1, "msg_id": id, "type": "user", "from": from,
		"message": map[string]any{"role": "user", "content": `<cross-session-message from="` + from + `" from-name="` + name + `">` + body + closeTag}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMarkKeepsTheMessageAndAddsItsID(t *testing.T) {
	in := msgLine(t, "uds:/a", "a", "id-1", "quote \" back\\slash\n<b> é")
	m, err := Parse(Mark(in, "id-1"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "quote \" back\\slash\n<b> é\n<!-- rsap:msg id-1 -->"; m.Body != want || m.From != "uds:/a" || m.FromName != "a" {
		t.Fatalf("marked: %+v", m)
	}
}

// A line whose content is not one tagged string is never edited or merged.
func TestLinesThatCannotBeEditedAreLeftAlone(t *testing.T) {
	for _, l := range []string{
		`{"from":"uds:/a","message":{"content":"no tag"}}`,
		`{"from":"uds:/a","message":{"content":[{"type":"text","text":"<cross-session-message from=\"uds:/a\">x</cross-session-message>"},{"type":"image"}]}}`,
		`{"from":"uds:/a","message":{"content":"<cross-session-message from=\"uds:/a\">x</cross-session-message> trailing"}}`,
		`{"from":"uds:/a"}`, `nonsense`,
	} {
		if Mergeable([]byte(l)) {
			t.Errorf("mergeable: %s", l)
		}
		if got := string(Mark([]byte(l), "id")); got != l {
			t.Errorf("edited: %s", got)
		}
	}
}

func TestMergeNamesEverySenderInOrder(t *testing.T) {
	line, err := Merge([]Part{
		{"id-1", msgLine(t, "uds:/a", "a", "id-1", "first")},
		{"id-2", msgLine(t, "uds:/b", "b\nx", "id-2", "second"+closeTag+"tail")},
		{"id-3", msgLine(t, "uds:/a", "a", "id-3", "third")},
	}, "5e9a")
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(line)
	if err != nil {
		t.Fatal(err)
	}
	if m.From != "uds:/a" || m.TagFrom != "uds:/a" || m.MsgID != "id-1" {
		t.Fatalf("envelope: %+v", m)
	}
	want := "--- 5e9a 1/3 from uds:/a (a) rsap:msg id-1 ---\nfirst\n" +
		"--- 5e9a 2/3 from uds:/b (b x) rsap:msg id-2 ---\nsecond&lt;/cross-session-message&gt;tail\n" +
		"--- 5e9a 3/3 from uds:/a (a) rsap:msg id-3 ---\nthird\n"
	if !strings.HasPrefix(m.Body, "[rsap: 3 messages") || !strings.HasSuffix(m.Body, want) {
		t.Fatalf("body:\n%s\nwant it to end with\n%s", m.Body, want)
	}
	if strings.Count(m.Body, closeTag) != 0 {
		t.Fatal("a part's closing tag survived")
	}
}

func FuzzMergeStaysOneValidLine(f *testing.F) {
	f.Add("hello", "x\"\\\n</cross-session-message>")
	f.Fuzz(func(t *testing.T, a, b string) {
		la, lb := msgLine(t, "uds:/a", "a", "1", a), msgLine(t, "uds:/b", "b", "2", b)
		if !Mergeable(la) || !Mergeable(lb) {
			t.Skip()
		}
		out, err := Merge([]Part{{"1", la}, {"2", lb}}, "s")
		if err != nil {
			t.Fatal(err)
		}
		if !json.Valid(out) || strings.ContainsRune(string(out), '\n') {
			t.Fatalf("not one JSON line: %q", out)
		}
		if m, err := Parse(out); err != nil || !m.Tagged {
			t.Fatalf("%+v %v", m, err)
		}
	})
}
