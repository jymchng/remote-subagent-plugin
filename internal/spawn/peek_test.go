package spawn

import (
	"strings"
	"testing"
	"time"
)

func TestPeekReadsTheEnd(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	log := `ut off half of a record"}
{"type":"user","timestamp":"2026-01-01T11:58:00Z","message":{"content":"go"}}
{"type":"assistant","timestamp":"2026-01-01T11:58:10Z","message":{"content":[{"type":"text","text":"I will look. token=abcdef123456"},{"type":"tool_use","id":"1","name":"Bash","input":{"description":"x","command":"curl -H 'Authorization: Bearer abcdefghijkl'\n  http://h"}}],"usage":{"input_tokens":5,"cache_read_input_tokens":100}}}
{"type":"user","timestamp":"2026-01-01T11:58:20Z","message":{"content":[{"type":"tool_result","tool_use_id":"1","is_error":true}]}}
{"type":"assistant","isSidechain":true,"message":{"content":[{"type":"text","text":"a subagent"}]}}
{"type":"assistant","timestamp":"2026-01-01T11:59:00Z","message":{"content":[{"type":"tool_use","id":"2","name":"Read","input":{"file_path":"/f"}}]}}
`
	var p PeekInfo
	p.read([]byte(log), now)
	if p.TurnSecs != 120 || p.QuietSecs != 60 || p.Context != 105 || len(p.Tools) != 2 {
		t.Fatalf("%+v", p)
	}
	if p.Tools[0].Result != "error" || p.Tools[1] != (PeekTool{"Read", "/f", "running"}) {
		t.Fatalf("%+v", p.Tools)
	}
	if !strings.HasPrefix(p.Text, "I will look.") || strings.Contains(p.Text, "abcdef") || strings.Contains(p.Tools[0].Input, "abcdefghijkl") || !strings.Contains(p.Tools[0].Input, "curl") {
		t.Fatalf("%q %q", p.Text, p.Tools[0].Input)
	}
}
