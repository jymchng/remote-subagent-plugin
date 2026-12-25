package hook

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// Fan-out (PRD-30): one call that starts several sessions, and the group they are in.

// Fan is the part of a spawn that says how many sessions, and in which group.
type Fan struct {
	Count    int      `json:"count,omitempty"`     // this many, with the same task
	Each     []string `json:"each,omitempty"`      // one for each item
	EachFile string   `json:"each_file,omitempty"` // the items are the lines of this file of the caller
	Group    string   `json:"group,omitempty"`     // "": named after the alias, when there are several
	Spread   string   `json:"spread,omitempty"`    // SpreadMachine: as evenly over the machines as they allow
}

// SpreadMachine is the one value of --spread.
const SpreadMachine = "machine"

// Codes of a refused fan-out.
const (
	CodeFanLimit = "fan_out_limit"  // more sessions than spawn.max_count
	CodeNone     = "none_started"   // no session of a fan-out started
	CodePartly   = "partly_started" // some did
)

// Many reports whether the spawn is a fan-out, be it of one session.
func (f Fan) Many() bool { return f.Count != 0 || len(f.Each) > 0 || f.EachFile != "" }

// SplitItems reads the value of --each.
func SplitItems(s string) ([]string, error) {
	items := strings.Split(s, "|")
	for i := range items {
		if items[i] = strings.TrimSpace(items[i]); items[i] == "" {
			return nil, errf(CodeBadValue, "--each %q: item %d is empty; write the items as \"a|b|c\"", s, i+1)
		}
	}
	return items, nil
}

// ParseFan reads the flags of a fan-out, given without their dashes.
func ParseFan(flags map[string]string) (f Fan, err error) {
	if v, ok := flags["count"]; ok {
		if f.Count, err = strconv.Atoi(v); err != nil || f.Count < 1 {
			return f, errf(CodeBadValue, "--count %q is not a number of sessions, 1 or more", v)
		}
	}
	if v, ok := flags["each"]; ok {
		if f.Each, err = SplitItems(v); err != nil {
			return f, err
		}
	}
	f.EachFile, f.Group, f.Spread = flags["each-file"], normalizeAlias(flags["group"]), flags["spread"]
	return f, nil
}

// Check refuses what does not go together. task is the text before anything is added to it.
func (f Fan) Check(kind Kind, machine, task string) error {
	ways := 0
	for _, given := range []bool{f.Count != 0, len(f.Each) > 0, f.EachFile != ""} {
		if given {
			ways++
		}
	}
	switch {
	case f.Count < 0:
		return errf(CodeBadValue, "--count must be 1 or more")
	case ways > 1:
		return errf(CodeBadValue, "--count, --each and --each-file exclude each other: --each starts one session per item")
	case f.Group != "" && entity.ValidAlias(f.Group) != nil:
		return errf(CodeBadValue, "--group %q cannot be the name of a group: use 1-32 lowercase letters, digits, '-' or '_', starting with a letter or digit, and not rsap or all", f.Group)
	case f.Spread != "" && f.Spread != SpreadMachine:
		return errf(CodeBadValue, "--spread %q: the only value is machine: no machine gets a second session before every other has one", f.Spread)
	case f.Spread != "" && !f.Many():
		return errf(CodeBadValue, "--spread needs --count, --each or --each-file")
	case f.Spread != "" && (kind != KindRemote || machine != "" && machine != "auto"):
		return errf(CodeBadValue, "--spread machine needs a RemoteClaudeSession with --machine auto: it chooses the machines")
	case (len(f.Each) > 0 || f.EachFile != "") && !strings.Contains(task, "{item}") && !strings.Contains(task, "{index}"):
		return errf(CodeBadValue, "the task has neither {item} nor {index}, so every session would get the same one: write {item} where the item belongs, or use --count")
	}
	return nil
}

// Fill is the task for one item: plain text, put in once. What an item says is not looked at again.
func Fill(task, item string, index int) string {
	return strings.NewReplacer("{item}", item, "{index}", strconv.Itoa(index)).Replace(task)
}

// FanItem is what became of one session of a fan-out.
type FanItem struct {
	Alias   string
	Item    string // "" with --count
	Machine string // where it was to start, when that was known
	Res     SpawnResult
	Err     error // it did not start
}

// FanResult is the outcome of a fan-out.
type FanResult struct {
	Group string
	Peer  string // the group's socket
	Items []FanItem
}

// Started counts the sessions that run.
func (r FanResult) Started() (n int) {
	for _, i := range r.Items {
		if i.Err == nil {
			n++
		}
	}
	return n
}

// ErrText splits an error into its code and the message without it.
func ErrText(err error) (code, msg string) {
	code = CodeSpawnFailed
	if ce, ok := err.(interface{ ErrorCode() string }); ok && ce.ErrorCode() != "" {
		code = ce.ErrorCode()
	}
	msg = err.Error()
	if e, ok := err.(*Error); ok {
		msg = e.Msg
	} else {
		msg = strings.TrimPrefix(msg, code+": ")
	}
	return code, strings.TrimRight(msg, ". ")
}

// maxFanReply is how much of each first reply the one answer to a fan-out carries.
const maxFanReply = 4 << 10

// fanText is the reply to a fan-out (P30-R6).
func fanText(kind Kind, with string, r FanResult) string {
	if r.Started() == 0 {
		return "[RSAP ERROR " + CodeNone + "] " + FanBody(r)
	}
	return notice(kind, with) + "\n\n" + FanBody(r)
}

// FanBody lists every session of a fan-out, those that did not start included.
func FanBody(r FanResult) string {
	var b strings.Builder
	n := r.Started()
	if n == 0 {
		fmt.Fprintf(&b, "None of the %d sessions started:\n", len(r.Items))
	} else {
		fmt.Fprintf(&b, "Started %d of %d sessions, in the group %s", n, len(r.Items), r.Group)
		if n < len(r.Items) {
			b.WriteString("; the others failed, which changes nothing for those that run")
		}
		fmt.Fprintf(&b, ".\n  group address: uds:%s\n", r.Peer)
		fmt.Fprintf(&b, "Message all of them: SendMessage(to=\"uds:%s\", message=\"...\"); each answers for itself. Prompts: `/wait @group:%s` (until all are done, with their answers), "+
			"`@group:%s /result`, `@group:%s /kill`. They keep running after this call.\n", r.Peer, r.Group, r.Group, r.Group)
	}
	replies, working, tell := 0, 0, 0
	for i, it := range r.Items {
		fmt.Fprintf(&b, "%d. %s", i+1, it.Alias)
		if it.Item != "" {
			fmt.Fprintf(&b, " {%s}", short(it.Item))
		}
		if it.Err != nil {
			code, msg := ErrText(it.Err)
			if it.Machine != "" {
				fmt.Fprintf(&b, " on %s", it.Machine)
			}
			fmt.Fprintf(&b, ": NOT STARTED [%s] %s\n", code, msg)
			continue
		}
		s := it.Res
		fmt.Fprintf(&b, " on machine %s: id %s, address uds:%s", s.Machine, s.ID, s.Peer)
		if s.Model != "" {
			fmt.Fprintf(&b, ", model %s", s.Model)
		}
		b.WriteString("\n")
		if s.Branch != "" {
			what := "worktree"
			if s.Copy {
				what = "copy of your repository"
			}
			fmt.Fprintf(&b, "   branch %s, in its own %s %s\n", s.Branch, what, s.Cwd)
		}
		if s.Note != "" {
			fmt.Fprintf(&b, "   note: %s\n", strings.TrimSpace(s.Note))
		}
		if s.FirstReply != "" {
			replies++
			text := strings.TrimRight(s.FirstReply, "\n")
			if len(text) > maxFanReply {
				text = strings.ToValidUTF8(text[:maxFanReply], "") + fmt.Sprintf("\n[cut: the prompt `@%s /result` shows all of it]", s.Alias)
			}
			fmt.Fprintf(&b, "----- first reply of %s -----\n%s\n----- end -----\n", s.Alias, text)
			continue
		}
		working++
		if s.WillTell {
			tell++
		}
	}
	if working > 0 {
		fmt.Fprintf(&b, "(%d still working.", working)
		if tell == working {
			b.WriteString(" The answer of each will arrive as a cross-session message when it is done; you need not ask for it.")
		}
		b.WriteString(")\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// short is an item for a list.
func short(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 60 {
		return string(r[:57]) + "..."
	}
	return s
}
