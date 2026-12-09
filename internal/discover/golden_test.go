package discover

import (
	"encoding/json"
	"os"
	"testing"
)

// ~/.claude/sessions/<pid>.json (PRD-10 P10-R1). Recorded from Claude Code 2.1.336.
func TestGoldenSessionFile(t *testing.T) {
	b, err := os.ReadFile("golden/session-interactive-2.1.336.json")
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		PID                 int    `json:"pid"`
		SessionID           string `json:"sessionId"`
		Cwd                 string `json:"cwd"`
		ProcStart           string `json:"procStart"`
		Kind                string `json:"kind"`
		MessagingSocketPath string `json:"messagingSocketPath"`
		Status              string `json:"status"`
		Version             string `json:"version"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	if s.PID == 0 || s.SessionID == "" || s.MessagingSocketPath == "" || s.ProcStart == "" || s.Kind == "" {
		t.Fatalf("a field discovery relies on is missing: %+v", s)
	}
}
