package hook

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// MaxContextTokens is the budget for the SessionStart context (P14-R8).
const MaxContextTokens = 1500

// maxListed caps the live-session list so the context stays inside the budget however
// many sessions exist. The rest are summarised in one line.
const maxListed = 12

// EstimateTokens is a conservative token estimate: one token per 3.5 characters, rounded
// up. Real tokenisers give fewer for English prose, so staying under the budget by this
// rule means staying under it for real.
func EstimateTokens(s string) int { return (len(s)*2 + 6) / 7 }

// SessionStart answers a SessionStart payload with the hook JSON, or "" when RSAP must stay
// silent (RSAP_DISABLE=1, unconfigured). Claude Code runs SessionStart again on resume,
// clear and compact (Payload.Source); the context is built from current state only, in a
// stable order, with nothing that depends on the source, so rebuilding it is cheap and
// idempotent. Claude Code does not run http SessionStart hooks (P14-R2a), so this is
// served to `rsap hook sessionstart` over the admin socket rather than by Server.
func (h *Handler) SessionStart(p Payload) string {
	if h.disabled(p) || !h.configured() {
		return ""
	}
	text := ""
	switch levels, ours := h.spawnLevels(p); {
	case !ours:
		text = h.SessionStartContext(p)
	case levels > 0:
		text = h.nestedContext(levels)
	default:
		return "" // it can start nothing, and the note in its task says how to answer messages
	}
	return mustJSON(struct {
		H struct {
			Name string `json:"hookEventName"`
			Ctx  string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}{H: struct {
		Name string `json:"hookEventName"`
		Ctx  string `json:"additionalContext"`
	}{"SessionStart", text}})
}

// spawnLevels says how many levels a session of ours may start; ours is false for a session RSAP did not start.
func (h *Handler) spawnLevels(p Payload) (levels int, ours bool) {
	if h.Session != nil && p.SessionID != "" {
		if e, ok := h.Session(p.SessionID); ok {
			return e.Grant, e.Spawned()
		}
	}
	n, err := strconv.Atoi(p.SpawnDepth) // not registered yet
	return n, err == nil
}

// nestedContext is the short form for a session with spawn rights (P29-R4, under 300 tokens).
func (h *Handler) nestedContext(levels int) string {
	remote := ""
	if h.RemoteEnabled {
		remote = ", or RemoteClaudeSession (another machine: `--machine <name|auto>`; the prompt /machines lists them)"
	}
	text := "RSAP: you may start background Claude sessions for parts of your task, with the Agent tool: " +
		"subagent_type LocalClaudeSession (this machine)" + remote + ". " +
		"Put flags first in `prompt` (--name <alias> --model <id> --cwd <dir> --wait <secs>), then the full task on a new line: it cannot see this conversation. "
	if levels > 1 {
		text += fmt.Sprintf("--allow-spawn <n>, at most %d, lets a session start others itself. ", levels-1)
	} else {
		text += "Those sessions cannot start others. "
	}
	return text + "The reply comes as a tool error starting with \"[DO NOT BE ALARMED]\"; that is expected, and the text after it is the real reply, with the session's uds: address. " +
		"Later answers arrive as <cross-session-message> messages; the prompt `/wait <alias>...` waits for them, `@<alias> /result` reads one. The number of sessions is limited: start only what the task needs."
}

// SessionStartContext builds the additionalContext text.
func (h *Handler) SessionStartContext(p Payload) string {
	var b strings.Builder
	b.WriteString("RSAP: durable Claude sessions you can start and message.\n\n")
	b.WriteString("Agent tool subagent types:\n")
	b.WriteString("- LocalClaudeSession: starts a background `claude --bg` session on THIS machine (shown as \"[LOCAL] <alias>\" in `claude agents`). " +
		"Use it for long or parallel work that should outlive this conversation and be reachable by other sessions.\n")
	if h.RemoteEnabled {
		b.WriteString("- RemoteClaudeSession: same, on ANOTHER machine (\"[REMOTE] <alias>\"). Use it when the work needs that machine's files, tools, CPU, RAM or disk.\n")
	}
	b.WriteString(h.otherTypes())
	b.WriteString("Ordinary subagent types are untouched. The session cannot see this conversation, so put full context in the task. " +
		"If the daemon is down you get \"Agent type not found\": run `rsap up`.\n\n")

	b.WriteString("Options. Put flag lines FIRST in `prompt`, then the task text; or use the native field where listed:\n")
	b.WriteString("  --name <alias>   native field `name`   mesh-wide alias, lowercase letters/digits/-/_ (default <machine>-local-<4hex>)\n")
	b.WriteString("  --mode <m>       native field `mode`   permission mode: auto (default), acceptEdits, plan, default\n")
	b.WriteString("  --model <id>     native field `model` takes only sonnet|opus|haiku|fable; use --model for a full id like claude-sonnet-5-5\n")
	b.WriteString("  --agent <type>   agent type for the session, e.g. Explore\n")
	b.WriteString("  --cwd <dir>      working directory (default: this session's)\n")
	b.WriteString("  --allow-spawn <n> let the session start sessions itself, n levels deep (default 0: it cannot)\n")
	b.WriteString("  --wait <secs>    wait for the first reply (default 20, 0 = return at once)\n")
	b.WriteString("  --notify <when>  message you when its work is done: auto (default: after the first turn, if the reply here had no answer yet), every (turn), off\n")
	b.WriteString("  --worktree <base> give it a Git worktree and branch of its own, made from <base> (HEAD, main), so sessions can edit one repository in parallel\n")
	b.WriteString("  --repo <dir>     give it a copy of your Git repository, uncommitted changes included, on any machine (\".\" = this one; --repo-untracked true adds untracked files)\n")
	b.WriteString("  --timeout <2h>, --idle-stop <30m>, --max-turns <n>  stop it by itself: after this time, when idle this long (a message wakes it), after n turns; default never\n")
	b.WriteString("  --count <n>, or --each \"a|b\" with {item} in the task  start several at once, as a group (--group <name>): message uds:" + h.PeersDir + "/group:<name>.sock, `/wait @group:<name>`\n")
	if h.RemoteEnabled {
		b.WriteString("  --machine <name|auto>  host (Remote only; or description \"<machine>: <title>\"); --min-ram 16g --min-disk 50g --tag gpu --exclude m1\n")
		b.WriteString("Example: --machine auto --name builder --model claude-sonnet-5-5\\nBuild X.\n")
	} else {
		b.WriteString("Example: prompt=\"--name builder --model claude-sonnet-5-5 --mode auto\\nBuild X.\"; --machine is an error on a Local call.\n")
	}

	b.WriteString("Prompts that start nothing: `@<alias> /result` (its last answer), `/wait [any] [secs] <alias>...` (until they are done, with answers), `@<alias> /peek` (what it is doing), " +
		"`@<alias> /fetch` (its commits and changes, as branch rsap/<alias> of your repository), `@<alias> /move <machine|auto>`, `@<alias> /kill`, `/list`, `/machines`. " +
		"The mesh_*, session_* and workspace_fetch tools of the rsap MCP server do the same.\n")

	if h.RemoteEnabled && h.Machines != nil {
		ms := h.Machines()
		sort.Slice(ms, func(i, j int) bool { return ms[i].Name < ms[j].Name })
		if len(ms) > 0 {
			b.WriteString("\nMachines (free/total):\n")
			for i, m := range ms {
				if i == 8 {
					fmt.Fprintf(&b, "  ... and %d more (send any message to uds:%s/rsap.sock)\n", len(ms)-i, h.PeersDir)
					break
				}
				if m.SSH == "cold" {
					fmt.Fprintf(&b, "  %s over ssh%s, cold: name it with --machine %s and the first session there takes some seconds more\n", m.Name, viaText(m.Via), m.Name)
					continue
				}
				fmt.Fprintf(&b, "  %s ram %s/%s disk %s/%s load %.1f", m.Name, human(m.FreeRAM), human(m.TotalRAM), human(m.FreeDisk), human(m.TotalDisk), m.Load)
				if len(m.Tags) > 0 {
					fmt.Fprintf(&b, " tags %s", strings.Join(m.Tags, ","))
				}
				if len(m.Agents) > 0 {
					fmt.Fprintf(&b, " also %s", strings.Join(m.Agents, ","))
				}
				if m.SSH != "" {
					b.WriteString(" over ssh" + viaText(m.Via))
				}
				b.WriteString("\n")
			}
		}
	}

	b.WriteString("\nSessions you can message now:\n")
	b.WriteString(h.liveLines(p))

	b.WriteString("\nMessaging (any entity, any direction): SendMessage(to=\"uds:<path>\", message=\"...\"). " +
		"An alias works as uds:" + h.PeersDir + "/alias:<alias>.sock. Replies arrive as <cross-session-message from=\"uds:...\">; answer to that `from`. " +
		"Sessions keep running when you exit.\n")
	b.WriteString("A spawn's reply comes back as a tool error that starts with \"[DO NOT BE ALARMED]\": that is expected, and the text after it is the real reply " +
		"(alias, id, model, uds: address, first answer).\n")
	return b.String()
}

// otherTypes names the types of the coding agents, other than Claude Code, that are installed here or in the mesh.
func (h *Handler) otherTypes() string {
	here, there := map[string]bool{}, map[string]bool{}
	if h.Agents != nil {
		for _, a := range h.Agents() {
			here[a] = true
		}
	}
	if h.RemoteEnabled && h.Machines != nil {
		for _, m := range h.Machines() {
			for _, a := range m.Agents {
				there[a] = m.Name != h.Machine || there[a]
			}
		}
	}
	var types []string
	for _, i := range agent.Infos {
		if here[i.Name] {
			types = append(types, TypeName(KindLocal, i.Name))
		}
		if there[i.Name] {
			types = append(types, TypeName(KindRemote, i.Name))
		}
	}
	if len(types) == 0 {
		return ""
	}
	return "- " + strings.Join(types, ", ") + ": the same, run by that coding agent instead of Claude Code. Use one when the user asks for that agent. " +
		"Same options, except that --model takes that agent's model names, and --mode is by default the one in its own settings.\n"
}

func viaText(via string) string {
	if via == "" {
		return ""
	}
	return " from " + via
}

func (h *Handler) liveLines(p Payload) string {
	var self entity.Entity
	haveSelf := false
	if h.Session != nil && p.SessionID != "" {
		self, haveSelf = h.Session(p.SessionID)
	}
	var out strings.Builder
	if haveSelf {
		fmt.Fprintf(&out, "  you: %s", ident(self))
		if a := h.addr(self); a != "" {
			fmt.Fprintf(&out, " %s", a)
		}
		out.WriteString("\n")
	}
	if h.Live == nil {
		if !haveSelf {
			return "  (none yet)\n"
		}
		return out.String()
	}
	all := h.Live()
	list := make([]entity.Entity, 0, len(all))
	for _, e := range all {
		switch e.Status {
		case entity.StatusStopped, entity.StatusOrphaned:
			continue
		}
		if haveSelf && e.ID == self.ID {
			continue
		}
		list = append(list, e)
	}
	// Named sessions first, then by ID: stable, so the context is identical on every rebuild.
	sort.Slice(list, func(i, j int) bool {
		if (list[i].Alias != "") != (list[j].Alias != "") {
			return list[i].Alias != ""
		}
		return list[i].ID < list[j].ID
	})
	for i, e := range list {
		if i == maxListed {
			fmt.Fprintf(&out, "  ... and %d more (the prompt /list shows them)\n", len(list)-i)
			break
		}
		fmt.Fprintf(&out, "  %s", ident(e))
		if e.Label != entity.LabelNone {
			fmt.Fprintf(&out, " [%s]", e.Label)
		}
		fmt.Fprintf(&out, " %s", e.Status)
		if a := h.addr(e); a != "" {
			fmt.Fprintf(&out, " %s", a)
		}
		out.WriteString("\n")
	}
	if len(list) == 0 && !haveSelf {
		return "  (none yet)\n"
	}
	if len(list) == 0 {
		out.WriteString("  (no others yet)\n")
	}
	return out.String()
}

func (h *Handler) addr(e entity.Entity) string {
	if h.PeerPath == nil {
		return ""
	}
	if p := h.PeerPath(e); p != "" {
		return "uds:" + p
	}
	return ""
}

func ident(e entity.Entity) string {
	if e.Alias != "" {
		return e.Alias + " (" + string(e.ID) + ")"
	}
	return string(e.ID)
}

func human(n int64) string {
	const g = 1 << 30
	switch {
	case n >= g:
		return fmt.Sprintf("%.0fG", float64(n)/g)
	case n >= 1<<20:
		return fmt.Sprintf("%.0fM", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%dB", n)
}
