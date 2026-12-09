package router

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// SYNTHETIC golden file (see internal/discover/golden/README.md): shape taken from
// rsap/wire.py, not recorded from Claude. This test pins our own parser's expectations only.
func TestSyntheticCrossSessionLine(t *testing.T) {
	b, err := os.ReadFile("golden/cross-session-line.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		From    string                   `json:"from"`
		Message struct{ Content string } `json:"message"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(m.From, "uds:") || !strings.Contains(m.Message.Content, "<cross-session-message from=") {
		t.Fatalf("unexpected line: %+v", m)
	}
}
