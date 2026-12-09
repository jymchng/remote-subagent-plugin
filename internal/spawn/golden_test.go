package spawn

import (
	"bufio"
	"encoding/json"
	"os"
	"testing"
)

// The record that ends a turn (AGENTS.md; PRD-11 P11-R5). Recorded from Claude Code 2.1.332.
func TestGoldenTurnDuration(t *testing.T) {
	f, err := os.Open("golden/turn-duration.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r struct {
			Type, Subtype string
			DurationMs    *int64 `json:"durationMs"`
			SessionKind   string `json:"sessionKind"`
		}
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if r.Type == "system" && r.Subtype == "turn_duration" && r.DurationMs != nil {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("want exactly 1 turn_duration record, got %d", n)
	}
}

// `claude agents --json --all` (PRD-11 P11-R2). Recorded from 2.1.339, names and cwds redacted.
func TestGoldenAgentsJSON(t *testing.T) {
	b, err := os.ReadFile("golden/agents-json.json")
	if err != nil {
		t.Fatal(err)
	}
	var es []struct {
		ID        string `json:"id"`
		SessionID string `json:"sessionId"`
		Kind      string `json:"kind"`
		State     string `json:"state"`
		Status    string `json:"status"`
		PID       int    `json:"pid"`
	}
	if err := json.Unmarshal(b, &es); err != nil {
		t.Fatal(err)
	}
	if len(es) == 0 {
		t.Fatal("empty golden file")
	}
	bg := 0
	for _, e := range es {
		if e.SessionID == "" {
			t.Errorf("entry without sessionId: %+v", e)
		}
		if e.Kind == "background" {
			bg++
			if len(e.ID) != 8 || e.SessionID[:8] != e.ID {
				t.Errorf("background id %q is not the first 8 hex of %q", e.ID, e.SessionID)
			}
		}
	}
	if bg == 0 {
		t.Error("no background entry recorded")
	}
}
