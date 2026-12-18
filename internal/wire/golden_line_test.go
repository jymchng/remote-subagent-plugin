package wire

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/golden/*.golden from the current code")

// checkGolden compares got with testdata/golden/<name>; -update-golden rewrites the file.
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

// TestGoldenCrossSessionLine runs the parser and the `from` rewrite on cross-session lines recorded
// from Claude Code 2.1.352 (P20-R5): one sent by a `claude --bg` session, one by an interactive
// session, each captured on a socket that SendMessage(to="uds:...") wrote to. A Claude upgrade that
// changes the line's keys, the tag's attributes or their order fails here.
func TestGoldenCrossSessionLine(t *testing.T) {
	files, _ := filepath.Glob("testdata/golden/cross-session-*.json")
	if len(files) < 2 {
		t.Fatalf("recorded lines missing: %v", files)
	}
	const newFrom, newName = "uds:/home/user/.rsap/peers/m1-0000abcd.sock", "m1:golden"
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			line := bytes.TrimRight(raw, "\n")

			// The key set of the line, pinned.
			var top map[string]json.RawMessage
			if err := json.Unmarshal(line, &top); err != nil {
				t.Fatal(err)
			}
			keys := make([]string, 0, len(top))
			for k := range top {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			checkGolden(t, name+".keys.golden", []byte(strings.Join(keys, "\n")+"\n"))

			m, err := Parse(line)
			if err != nil {
				t.Fatal(err)
			}
			if !m.Tagged || !strings.HasPrefix(m.From, "uds:") || m.TagFrom != m.From || m.MsgID == "" || m.Type != "user" || m.FromName == "" {
				t.Fatalf("parsed line lacks what the router relies on: %+v", m)
			}
			pj, _ := json.MarshalIndent(m, "", "  ")
			checkGolden(t, name+".parse.golden", append(pj, '\n'))

			out, err := RewriteFrom(line, newFrom, newName)
			if err != nil {
				t.Fatal(err)
			}
			sc, err := Scan(line)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(sc.RewriteFrom(newFrom, newName), out) {
				t.Fatal("Scan().RewriteFrom differs from RewriteFrom")
			}
			if sc.MsgID() != m.MsgID {
				t.Fatalf("Scan().MsgID %q, Parse %q", sc.MsgID(), m.MsgID)
			}
			m2, err := Parse(out)
			if err != nil {
				t.Fatal(err)
			}
			if m2.From != newFrom || m2.TagFrom != newFrom || m2.FromName != newName || m2.Body != m.Body || m2.MsgID != m.MsgID {
				t.Fatalf("rewritten line: %+v", m2)
			}
			// everything but from and from-name is byte-identical (other attributes and keys included)
			for _, keep := range []string{`from-mode=\"`, `"config_dir_id":`, `"priority":"next"`, `"msgV":1`} {
				if bytes.Contains(line, []byte(keep)) != bytes.Contains(out, []byte(keep)) {
					t.Fatalf("rewrite dropped %s", keep)
				}
			}
			var again map[string]json.RawMessage
			if err := json.Unmarshal(out, &again); err != nil {
				t.Fatalf("rewritten line is not JSON: %v", err)
			}
			checkGolden(t, name+".rewrite.golden", append(out, '\n'))
		})
	}
}
