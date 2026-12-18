package discover

import (
	"bytes"
	"encoding/json"
	"flag"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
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

// TestGoldenSessionFiles parses ~/.claude/sessions/<pid>.json files recorded from Claude Code 2.1.352
// (a `claude --bg` session and an interactive one, P20-R5) with the real parser and pins what
// discovery takes from them. 2.1.352 writes kind "bg" for a background session (`claude agents`
// says "background"); both must map to the background role.
func TestGoldenSessionFiles(t *testing.T) {
	files, _ := filepath.Glob("testdata/golden/session-*.json")
	if len(files) < 2 {
		t.Fatalf("recorded session files missing: %v", files)
	}
	wantRole := map[string]entity.Role{"bg": entity.RoleBG, "fg": entity.RoleFG}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		t.Run(name, func(t *testing.T) {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			var pid struct{ PID int }
			if err := json.Unmarshal(b, &pid); err != nil {
				t.Fatal(err)
			}
			s, err := parseSessionFile(b, pid.PID)
			if err != nil {
				t.Fatal(err)
			}
			if s.MessagingSocketPath == "" || s.SessionID == "" || s.ProcStart == "" || s.Version == "" {
				t.Fatalf("a field discovery relies on is missing: %+v", s)
			}
			if in, ok := InTestedRange(s.Version); !ok || !in {
				t.Logf("recorded version %s is outside TestedMin..TestedMax (%s..%s)", s.Version, TestedMin, TestedMax)
			}
			sc := &Scanner{warnKind: map[string]bool{}, log: slog.New(slog.DiscardHandler)}
			kind := strings.Split(name, "-")[1]
			if r := sc.roleOf(s.Kind); r != wantRole[kind] {
				t.Fatalf("kind %q maps to role %q, want %q", s.Kind, r, wantRole[kind])
			}
			if len(sc.warnKind) != 0 {
				t.Fatalf("kind %q is unknown to discovery", s.Kind)
			}
			out, _ := json.MarshalIndent(struct {
				PID                                                  int
				SessionID, Short, Cwd, ProcStart, Kind, Socket, Name string
				Status, Version                                      string
				StartedAt                                            int64
			}{s.PID, s.SessionID, s.short, s.Cwd, string(s.ProcStart), s.Kind, s.MessagingSocketPath, s.Name, s.Status, s.Version, s.StartedAt}, "", "  ")
			checkGolden(t, name+".parsed.golden", append(out, '\n'))
		})
	}
}
