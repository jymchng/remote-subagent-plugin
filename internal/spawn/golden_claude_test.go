package spawn

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/golden/*.golden from the current code")

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	p := filepath.Join("testdata", "golden", name)
	if *updateGolden {
		if err := os.WriteFile(p, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run with -update-golden to create it)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s changed:\n got  %s\n want %s", name, got, want)
	}
}

// TestGoldenBackgroundedOutput: what `claude --bg` printed in 2.1.352 (the id is now followed by
// " · <name>") still yields the 8-hex id.
func TestGoldenBackgroundedOutput(t *testing.T) {
	b, err := os.ReadFile("testdata/golden/bg-stdout-2.1.352.txt")
	if err != nil {
		t.Fatal(err)
	}
	if id := parseBackgrounded(string(b)); id != "104d4b3f" {
		t.Fatalf("parseBackgrounded = %q, want 104d4b3f", id)
	}
}

// TestGoldenAgentsJSON runs the real fetchAgents against `claude agents --json --all` recorded from
// 2.1.352 (a background and an interactive session), through a stand-in claude that prints it.
func TestGoldenAgentsJSONRecorded(t *testing.T) {
	golden, err := filepath.Abs("testdata/golden/agents-json-2.1.352.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec cat '"+golden+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Machine: "m1", Registry: registry.New("m1"), ClaudeBin: bin, ClaudeHome: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.fetchAgents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	bg := 0
	for _, r := range rows {
		if r.SessionID == "" || r.Kind == "" {
			t.Fatalf("row without sessionId or kind: %+v", r)
		}
		if r.Kind == "background" {
			bg++
			if len(r.ID) != 8 || r.SessionID[:8] != r.ID {
				t.Fatalf("background id %q is not the first 8 hex of %q", r.ID, r.SessionID)
			}
		}
	}
	if bg != 1 || len(rows) != 2 {
		t.Fatalf("want 1 background row of 2, got %d of %d", bg, len(rows))
	}
	out, _ := json.MarshalIndent(rows, "", "  ")
	checkGolden(t, "agents-json-2.1.352.parsed.golden", append(out, '\n'))
}

// TestGoldenTranscript tails a `claude --bg` transcript recorded from 2.1.352 (trimmed to the records
// the tailer reads; thinking text and signatures redacted): one turn, ended by turn_duration, with
// the model it ran on and the last assistant text as the reply.
func TestGoldenTranscriptRecorded(t *testing.T) {
	tl := &tailer{path: "testdata/golden/transcript-bg-2.1.352.jsonl"}
	st := tl.poll()
	if st.turns != 1 || st.reply(0) != "done" || st.model != "gpt-6-luna" || st.apiError(0) {
		t.Fatalf("transcript state %+v", st)
	}
	out, _ := json.MarshalIndent(struct {
		Turns   int
		Model   string
		Agent   string
		Replies []string
		Errs    []bool
	}{st.turns, st.model, st.agent, st.replies, st.errs}, "", "  ")
	checkGolden(t, "transcript-bg-2.1.352.state.golden", append(out, '\n'))
}
