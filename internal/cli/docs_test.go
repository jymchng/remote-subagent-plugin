package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/config"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
)

const usageDoc = "../../docs/USAGE.md"

// settingsTable is the table of docs/USAGE.md, written from the code: `go test ./internal/cli -run TestUsageDoc -update`.
func settingsTable() string {
	var b strings.Builder
	b.WriteString("| key | default | reloads | meaning |\n|---|---|---|---|\n")
	for _, d := range config.Defs {
		def, hot := "", ""
		if d.Default != "" {
			def = "`" + d.Default + "`"
		}
		if d.Hot {
			hot = "yes"
		}
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", d.Name(), def, hot, strings.ReplaceAll(d.Meaning, "|", "\\|"))
	}
	return b.String()
}

// The user documentation names every spawn flag and every setting with its present default.
func TestUsageDocCoversFlagsAndSettings(t *testing.T) {
	b, err := os.ReadFile(usageDoc)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	if *updateGolden {
		i := strings.Index(doc, "| key | default | reloads | meaning |")
		j := strings.Index(doc, "\n## Errors")
		if i < 0 || j < i {
			t.Fatal("no settings table in docs/USAGE.md")
		}
		doc = doc[:i] + settingsTable() + doc[j:]
		if err := os.WriteFile(usageDoc, []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(doc, settingsTable()) {
		t.Error("the settings table is out of date: run this test with -update")
	}
	for _, f := range hook.Flags {
		if !strings.Contains(doc, "`--"+f+" <") {
			t.Errorf("docs/USAGE.md does not explain --%s", f)
		}
	}
}

// The website shows the version that is being released.
func TestWebsiteShowsThePluginVersion(t *testing.T) {
	b, err := os.ReadFile("../../.claude-plugin/plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	var p struct{ Version string }
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	s, err := os.ReadFile("../../website/src/lib/site.ts")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(s), `version: "`+p.Version+`"`) {
		t.Errorf("website/src/lib/site.ts does not say version %s", p.Version)
	}
}
