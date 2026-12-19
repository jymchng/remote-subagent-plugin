package cli

import (
	"encoding/json"
	"fmt"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
	"os"
	"regexp"
	"strings"
)

// Check levels reported by doctor.
const (
	levelOK   = "ok"
	levelWarn = "warn"
	levelFail = "fail"
)

// doctorCheck is one line of doctor output.
type doctorCheck struct {
	Name   string `json:"name"`
	Level  string `json:"level"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

var envVarRef = lazyre.New(`\$\{?([A-Za-z_][A-Za-z0-9_]*)\}?`)

// lintHooksFile lints a Claude Code hooks.json (PRD-14 P14-R2a):
//   - invalid JSON: fail;
//   - a SessionStart hook of type "http": fail (Claude Code ignores them);
//   - a PreToolUse matcher that does not cover Agent: warn;
//   - a PreToolUse http hook with a header using $VAR that is not listed in
//     allowedEnvVars: warn.
func lintHooksFile(path string) []doctorCheck {
	name := "hooks " + path
	raw, err := os.ReadFile(path)
	if err != nil {
		return []doctorCheck{{Name: name, Level: levelFail,
			Detail: "cannot read: " + err.Error(), Fix: "check the path to the hooks.json file"}}
	}
	var doc struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type           string            `json:"type"`
				URL            string            `json:"url"`
				Headers        map[string]string `json:"headers"`
				AllowedEnvVars []string          `json:"allowedEnvVars"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return []doctorCheck{{Name: name, Level: levelFail,
			Detail: "invalid JSON: " + err.Error(), Fix: "fix the JSON syntax, or regenerate the file with `rsap configure`"}}
	}
	var out []doctorCheck
	for _, g := range doc.Hooks["SessionStart"] {
		for _, h := range g.Hooks {
			if strings.EqualFold(h.Type, "http") {
				out = append(out, doctorCheck{Name: name + " SessionStart", Level: levelFail,
					Detail: "SessionStart hook has type \"http\"; Claude Code ignores http SessionStart hooks",
					Fix:    "use type \"command\" (e.g. `rsap hook sessionstart`) for SessionStart (PRD-14 P14-R2a)"})
			}
		}
	}
	pre := doc.Hooks["PreToolUse"]
	covered := false
	for _, g := range pre {
		if matcherCoversAgent(g.Matcher) {
			covered = true
		}
		for _, h := range g.Hooks {
			if !strings.EqualFold(h.Type, "http") {
				continue
			}
			allowed := map[string]bool{}
			for _, v := range h.AllowedEnvVars {
				allowed[v] = true
			}
			for hk, hv := range h.Headers {
				for _, m := range envVarRef.FindAllStringSubmatch(hv, -1) {
					if !allowed[m[1]] {
						out = append(out, doctorCheck{Name: name + " PreToolUse", Level: levelWarn,
							Detail: fmt.Sprintf("header %q uses $%s but allowedEnvVars does not list it; Claude Code will not expand it", hk, m[1]),
							Fix:    fmt.Sprintf("add %q to the hook's allowedEnvVars", m[1])})
					}
				}
			}
		}
	}
	if len(pre) > 0 && !covered {
		out = append(out, doctorCheck{Name: name + " PreToolUse", Level: levelWarn,
			Detail: "no PreToolUse matcher covers the Agent tool",
			Fix:    "use matcher \"Agent|Task\" so RemoteClaudeSession calls reach RSAP"})
	}
	if len(pre) == 0 {
		out = append(out, doctorCheck{Name: name + " PreToolUse", Level: levelWarn,
			Detail: "no PreToolUse hook defined",
			Fix:    "add a PreToolUse hook with matcher \"Agent|Task\""})
	}
	if len(out) == 0 {
		out = append(out, doctorCheck{Name: name, Level: levelOK, Detail: "hooks file looks correct"})
	}
	return out
}

// matcherCoversAgent reports whether a PreToolUse matcher (a regexp over the
// tool name; empty or "*" match everything) matches "Agent".
func matcherCoversAgent(m string) bool {
	if m == "" || m == "*" {
		return true
	}
	re, err := regexp.Compile("^(?:" + m + ")$")
	if err != nil {
		return false
	}
	return re.MatchString("Agent")
}
