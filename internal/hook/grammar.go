package hook

import (
	crand "crypto/rand"
	"encoding/hex"
	"fmt"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// The flag grammar (PRD-14 P14-R7 and R7a).
//
// A call's `prompt` may start with a block of RSAP flags. Each line of the block begins with
// a token of the form `--word`; the first line that does not, or a line that is exactly `--`,
// or the end of the prompt, ends the block and the rest is the task:
//
//	--machine auto --name builder --model claude-sonnet-5-5
//	--mode plan --agent Explore --tag gpu
//	Build a FastAPI URL shortener ...
//
// Values may be quoted ('a b', "a b"), and `--key=value` and `--key value` both work. Where
// Claude Code keeps a native Agent field, that field is used as the fallback (R7a).

// Flags is the list of valid flags, in the order the error and the context show them.
var Flags = []string{"machine", "name", "model", "mode", "agent", "cwd", "wait", "min-ram", "min-disk", "tag", "exclude", "allow-spawn", "notify", "worktree", "repo", "repo-untracked", "timeout", "idle-stop", "max-turns", "count", "each", "each-file", "group", "spread"}

// When the session that started another one is told what became of the work (PRD-24).
const (
	NotifyAuto  = "auto"  // at the end of the first turn, unless the reply to the spawn had its answer
	NotifyEvery = "every" // at the end of every turn
	NotifyOff   = "off"
)

// ValidNotify reports whether s is a value of --notify.
func ValidNotify(s string) bool { return s == NotifyAuto || s == NotifyEvery || s == NotifyOff }

// DefaultWait is how long a spawn waits for the new session's first reply (P12-R5).
const DefaultWait = 20 * time.Second

// MaxWait keeps the call inside the hook timeout of 1,800 s (P14-R11).
const MaxWait = 1700 * time.Second

// Stable error codes of Error.Code.
const (
	CodeUnknownFlag   = "unknown_flag"
	CodeBadValue      = "bad_flag_value"
	CodeMachineOnLoc  = "machine_on_local"
	CodeEmptyTask     = "empty_task"
	CodeBadAlias      = "bad_alias"
	CodeSpawnFailed   = "spawn_failed"
	CodeNotConfigured = "not_configured"
	CodeDepth         = "depth_exceeded" // PRD-29
	CodeCallerUnknown = "caller_unknown"
)

// Error is a request error with a stable code, shown to the model in the deny reason.
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string     { return e.Code + ": " + e.Msg }
func (e *Error) ErrorCode() string { return e.Code }

func errf(code, format string, a ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, a...)}
}

// Call is a parsed Agent call for one of our subagent types.
type Call struct {
	Kind       Kind
	Machine    string // "", "auto" or a machine name. Always "" for Local.
	Alias      string // always valid (entity.ValidAlias), generated when not given
	AliasGiven bool
	Model      string // "" = the machine default
	Mode       string // Claude permission mode
	Agent      string
	With       string // the coding agent, from the subagent type
	Cwd        string // "" = the caller's cwd
	Wait       time.Duration
	MinRAM     int64 // bytes
	MinDisk    int64 // bytes
	Tags       []string
	Exclude    []string
	Task       string // the prompt without the flag block
	Title      string // the description without its machine prefix
	Background bool
	AllowSpawn int    // levels the new session may start itself
	Notify     string // NotifyAuto, NotifyEvery or NotifyOff
	Worktree   string // the branch or commit to base a new Git worktree on; "" = none
	Repo       string // the Git repository of the caller to give the session a copy of; "" = none
	Untracked  bool   // with its untracked files
	Policy     entity.Policy
	Fan        Fan // several sessions at once, and their group (PRD-30)
}

// ParseOptions carries what the parser needs from outside.
type ParseOptions struct {
	LocalMachine   string            // this machine, for the default alias
	PermissionMode string            // payload permission_mode, seeds the default mode
	Rand           func() string     // 4 hex characters; crypto/rand when nil
	KnownMachine   func(string) bool // optional, for the "machine: title" description form
}

var (
	flagTokRe   = lazyre.New(`^--[A-Za-z][A-Za-z0-9-]*(=|$)`)
	descMachRe  = lazyre.New(`^([a-z0-9][a-z0-9-]{0,31}|auto):[ \t]+(\S.*)$`)
	modelRe     = lazyre.New(`^[A-Za-z0-9][A-Za-z0-9._:/\[\]-]{0,99}$`)
	agentRe     = lazyre.New(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
	modeRe      = lazyre.New(`^[A-Za-z][A-Za-z0-9]{0,31}$`)
	tagRe       = lazyre.New(`^[a-z0-9][a-z0-9._-]{0,31}$`)
	sizeRe      = lazyre.New(`^(\d+(?:\.\d+)?)\s*([kmgt]?)(?:i?b)?$`)
	spaceRunRe  = lazyre.New(`\s+`)
	validFlagFn = func() map[string]bool {
		m := map[string]bool{}
		for _, f := range Flags {
			m[f] = true
		}
		return m
	}()
)

// ParseCall parses one Agent call of the given kind.
func ParseCall(kind Kind, in ToolInput, o ParseOptions) (Call, error) {
	c := Call{Kind: kind, With: AgentOf(in.SubagentType), Background: in.RunInBackground}
	flags := map[string]string{}
	var multi = map[string][]string{} // tag and exclude accumulate
	set := func(k, v string) {
		if k == "tag" || k == "exclude" {
			multi[k] = append(multi[k], v)
			return
		}
		flags[k] = v
	}

	task := in.Prompt
	// 1. flag block in the prompt.
	block, rest, err := splitFlagBlock(task)
	if err != nil {
		return Call{}, err
	}
	if block != nil {
		task = rest
		if err := parseFlagLines(block, set); err != nil {
			return Call{}, err
		}
	}

	// 3. the description: flags in it (lowest priority than the prompt), or "machine: title".
	title := in.Description
	descFlags := map[string]string{}
	descMulti := map[string][]string{}
	if dblock, drest, derr := splitFlagBlock(title); derr == nil && dblock != nil {
		title = strings.TrimSpace(drest)
		if err := parseFlagLines(dblock, func(k, v string) {
			if k == "tag" || k == "exclude" {
				descMulti[k] = append(descMulti[k], v)
			} else {
				descFlags[k] = v
			}
		}); err != nil {
			return Call{}, err
		}
	} else if kind != KindLocal {
		if m := descMachRe.FindStringSubmatch(strings.TrimSpace(title)); m != nil &&
			(m[1] == "auto" || o.KnownMachine == nil || o.KnownMachine(m[1])) {
			if _, has := flags["machine"]; !has {
				if _, has := descFlags["machine"]; !has {
					descFlags["machine"] = m[1]
				}
			}
			title = m[2]
		}
	}
	for k, v := range descFlags {
		if _, has := flags[k]; !has {
			flags[k] = v
		}
	}
	for k, v := range descMulti {
		if len(multi[k]) == 0 {
			multi[k] = v
		}
	}

	c.Task = strings.TrimSpace(task)
	c.Title = strings.TrimSpace(title)

	// machine (D16): never on a Local call.
	if m, ok := flags["machine"]; ok {
		if kind == KindLocal {
			return Call{}, errf(CodeMachineOnLoc, "a LocalClaudeSession always runs on the caller's machine and takes no machine (got machine %q); use RemoteClaudeSession to choose a machine", m)
		}
		if m != "auto" && !strings.HasPrefix(m, "ssh://") && !entity.ValidMachine(strings.TrimPrefix(m, "ssh:")) {
			return Call{}, errf(CodeBadValue, "--machine %q is not a machine name or auto", m)
		}
		c.Machine = m
	}

	// alias (D18): prompt --name, else native name, else generated.
	name, haveName := flags["name"]
	if !haveName {
		name, haveName = in.Name, in.Name != ""
	}
	if haveName {
		a := normalizeAlias(name)
		if err := entity.ValidAlias(a); err != nil {
			return Call{}, errf(CodeBadAlias, "name %q cannot be an alias: use 1-32 lowercase letters, digits, '-' or '_', starting with a letter or digit, and not rsap or all", name)
		}
		c.Alias, c.AliasGiven = a, true
	} else {
		r := o.Rand
		if r == nil {
			r = rand4
		}
		c.Alias = defaultAlias(o.LocalMachine, kind, r())
	}

	// model: a prompt flag (full id allowed) wins over the native enum alias.
	model, haveModel := flags["model"]
	if !haveModel {
		model = in.Model
	}
	if model != "" && !modelRe.MatchString(model) {
		return Call{}, errf(CodeBadValue, "--model %q is not a model id or alias", model)
	}
	c.Model = model

	// mode (D17): prompt --mode, else native mode, else the default.
	mode, haveMode := flags["mode"]
	if !haveMode {
		mode = in.Mode
	}
	if mode == "" {
		mode = DefaultMode(o.PermissionMode)
		if c.With != "" && mode != "plan" {
			mode = "" // the one in the agent's own settings
		}
	}
	if mode != "" && !modeRe.MatchString(mode) {
		return Call{}, errf(CodeBadValue, "--mode %q is not a permission mode (for example auto, acceptEdits, plan, default)", mode)
	}
	c.Mode = mode

	if v := flags["agent"]; v != "" {
		if !agentRe.MatchString(v) {
			return Call{}, errf(CodeBadValue, "--agent %q is not an agent type name", v)
		}
		c.Agent = v
	}
	if v := flags["cwd"]; v != "" {
		if strings.ContainsRune(v, 0) || len(v) > 4096 {
			return Call{}, errf(CodeBadValue, "--cwd is not a usable path")
		}
		c.Cwd = v
	}

	// wait: seconds or a Go duration. run_in_background returns at once unless --wait is given.
	c.Wait = DefaultWait
	if c.Background {
		c.Wait = 0
	}
	if v, ok := flags["wait"]; ok {
		d, err := parseWait(v)
		if err != nil {
			return Call{}, errf(CodeBadValue, "--wait %q: %v", v, err)
		}
		c.Wait = d
	}
	if v, ok := flags["allow-spawn"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 100 {
			return Call{}, errf(CodeBadValue, "--allow-spawn %q is not a number of levels, such as 1", v)
		}
		c.AllowSpawn = n
	}
	c.Notify = NotifyAuto
	if v, ok := flags["notify"]; ok {
		if !ValidNotify(v) {
			return Call{}, errf(CodeBadValue, "--notify %q is not auto, every or off", v)
		}
		c.Notify = v
	}
	c.Worktree = flags["worktree"]
	if c.Worktree != "" && kind == KindRemote && c.Cwd == "" {
		return Call{}, errf(CodeBadValue, "--worktree needs --cwd on a RemoteClaudeSession: the absolute path of the Git repository on that machine")
	}
	c.Repo = flags["repo"]
	if c.Repo != "" && (c.Cwd != "" || c.Worktree != "") {
		return Call{}, errf(CodeBadValue, "--repo gives the session a directory of its own, so it cannot go with --cwd or --worktree")
	}
	if v, ok := flags["repo-untracked"]; ok {
		b, err := strconv.ParseBool(v)
		if err != nil || c.Repo == "" {
			return Call{}, errf(CodeBadValue, "--repo-untracked %q: want true or false, together with --repo", v)
		}
		c.Untracked = b
	}
	for name, read := range map[string]func(string) error{
		"timeout":   func(v string) error { return entity.SetSpan(&c.Policy.Timeout, v) },
		"idle-stop": func(v string) error { return entity.SetSpan(&c.Policy.IdleStop, v) },
		"max-turns": func(v string) error { return entity.SetTurns(&c.Policy.MaxTurns, v) },
	} {
		if v, ok := flags[name]; ok {
			if err := read(v); err != nil {
				return Call{}, errf(CodeBadValue, "--%s: %v", name, err)
			}
		}
	}
	if v, ok := flags["min-ram"]; ok {
		n, err := parseSize(v)
		if err != nil {
			return Call{}, errf(CodeBadValue, "--min-ram %q: %v", v, err)
		}
		c.MinRAM = n
	}
	if v, ok := flags["min-disk"]; ok {
		n, err := parseSize(v)
		if err != nil {
			return Call{}, errf(CodeBadValue, "--min-disk %q: %v", v, err)
		}
		c.MinDisk = n
	}
	for _, v := range multi["tag"] {
		for _, t := range strings.Split(v, ",") {
			t = strings.ToLower(strings.TrimSpace(t))
			if t == "" {
				continue
			}
			if !tagRe.MatchString(t) {
				return Call{}, errf(CodeBadValue, "--tag %q: tags are 1-32 lowercase letters, digits, '.', '_' or '-'", t)
			}
			c.Tags = append(c.Tags, t)
		}
	}
	for _, v := range multi["exclude"] {
		for _, t := range strings.Split(v, ",") {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			if !entity.ValidMachine(t) {
				return Call{}, errf(CodeBadValue, "--exclude %q is not a machine name", t)
			}
			c.Exclude = append(c.Exclude, t)
		}
	}

	if c.Task == "" {
		return Call{}, errf(CodeEmptyTask, "the prompt has no task text: put flags first, then a line saying what the session should do")
	}
	if c.Fan, err = ParseFan(flags); err == nil {
		err = c.Fan.Check(kind, c.Machine, c.Task)
	}
	if err != nil {
		return Call{}, err
	}
	return c, nil
}

// DefaultMode is the permission mode for a spawn when neither --mode nor the native mode
// field gives one. D17 says "default stays auto", so the answer is auto, with one
// exception: a foreground session in `plan` mode is asking for read-only work, and a
// background session that silently ran in auto mode would escape that, so `plan` is kept.
// Every other foreground mode (default, acceptEdits, bypassPermissions, dontAsk, auto) maps
// to auto, since a background session has nobody to answer permission prompts.
func DefaultMode(callerMode string) string {
	if callerMode == "plan" {
		return "plan"
	}
	return "auto"
}

func normalizeAlias(s string) string {
	s = entity.StripLabel(s)
	s = strings.ToLower(strings.TrimSpace(s))
	return spaceRunRe.ReplaceAllString(s, "-")
}

// defaultAlias is <machine>-local-<4hex> (P12-R3). The machine part is cut so the whole
// alias stays within 32 characters and valid.
// DefaultAlias makes an alias for a session that was given none.
func DefaultAlias(machine string, kind Kind) string { return defaultAlias(machine, kind, rand4()) }

func defaultAlias(machine string, kind Kind, hex4 string) string {
	word := "local"
	if kind == KindRemote {
		word = "remote"
	}
	if !entity.ValidMachine(machine) {
		machine = "rsap"
	}
	hex4 = sanitizeHex(hex4)
	suffix := "-" + word + "-" + hex4
	if max := 32 - len(suffix); len(machine) > max {
		machine = strings.TrimRight(machine[:max], "-")
		if machine == "" {
			machine = "m"
		}
	}
	return machine + suffix
}

func sanitizeHex(s string) string {
	out := make([]byte, 0, 4)
	for i := 0; i < len(s) && len(out) < 4; i++ {
		if c := s[i]; c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			out = append(out, c)
		}
	}
	for len(out) < 4 {
		out = append(out, '0')
	}
	return string(out)
}

func rand4() string {
	var b [2]byte
	if _, err := crand.Read(b[:]); err != nil {
		return "0000"
	}
	return hex.EncodeToString(b[:])
}

// splitFlagBlock returns the flag lines and the remaining task, or block==nil when the text
// does not start with a flag. Blank lines before the first flag are skipped.
func splitFlagBlock(s string) (block []string, rest string, err error) {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	i := 0
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	start := i
	for i < len(lines) {
		toks, terr := tokenize(lines[i])
		if terr != nil {
			if i == start {
				// An unterminated quote on the first line is only an error when it is a flag line.
				if t := strings.TrimSpace(lines[i]); strings.HasPrefix(t, "--") && flagTokRe.MatchString(firstWord(t)) {
					return nil, "", errf(CodeBadValue, "%v in %q", terr, lines[i])
				}
			} else if t := strings.TrimSpace(lines[i]); strings.HasPrefix(t, "--") && flagTokRe.MatchString(firstWord(t)) {
				return nil, "", errf(CodeBadValue, "%v in %q", terr, lines[i])
			}
			break
		}
		if len(toks) == 0 || !isFlagTok(toks[0]) {
			break
		}
		i++
	}
	if i == start {
		// A lone "--" with nothing before it is a terminator with an empty block: treat as no block.
		return nil, s, nil
	}
	block = lines[start:i]
	if i < len(lines) && strings.TrimSpace(lines[i]) == "--" {
		i++
	} else if i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	return block, strings.Join(lines[i:], "\n"), nil
}

func firstWord(s string) string {
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i]
	}
	return s
}

type token struct {
	text   string
	quoted bool // the token began with a quote, so it is a value even if it starts with "--"
}

func isFlagTok(t token) bool { return !t.quoted && flagTokRe.MatchString(t.text) }

// tokenize splits a line shell-style: whitespace separates, '...' is literal, "..." allows
// \" and \\ escapes, and quotes may appear in the middle of a token (--name="a b").
func tokenize(line string) ([]token, error) {
	var out []token
	var cur strings.Builder
	in := false
	firstQuoted := false
	flush := func() {
		if in {
			out = append(out, token{text: cur.String(), quoted: firstQuoted})
		}
		cur.Reset()
		in, firstQuoted = false, false
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r':
			flush()
		case c == '\'' || c == '"':
			if !in {
				in, firstQuoted = true, true
			}
			q := c
			j := i + 1
			closed := false
			for ; j < len(line); j++ {
				if line[j] == q {
					closed = true
					break
				}
				if q == '"' && line[j] == '\\' && j+1 < len(line) && (line[j+1] == '"' || line[j+1] == '\\') {
					j++
				}
				cur.WriteByte(line[j])
			}
			if !closed {
				return nil, fmt.Errorf("unterminated %c quote", q)
			}
			i = j
		default:
			if !in {
				in = true
			}
			cur.WriteByte(c)
		}
	}
	flush()
	return out, nil
}

func parseFlagLines(lines []string, set func(k, v string)) error {
	for _, ln := range lines {
		toks, err := tokenize(ln)
		if err != nil {
			return errf(CodeBadValue, "%v in %q", err, ln)
		}
		for i := 0; i < len(toks); i++ {
			t := toks[i]
			if !isFlagTok(t) {
				return errf(CodeBadValue, "unexpected %q after a flag: quote values that contain spaces", t.text)
			}
			key, val, hasVal := strings.Cut(t.text[2:], "=")
			key = strings.ToLower(key)
			if !validFlagFn[key] {
				return errf(CodeUnknownFlag, "unknown flag --%s; valid flags are %s", key, flagList())
			}
			if !hasVal {
				if i+1 >= len(toks) || isFlagTok(toks[i+1]) {
					return errf(CodeBadValue, "flag --%s needs a value", key)
				}
				i++
				val = toks[i].text
			}
			set(key, val)
		}
	}
	return nil
}

func flagList() string {
	parts := make([]string, len(Flags))
	for i, f := range Flags {
		parts[i] = "--" + f
	}
	return strings.Join(parts, ", ")
}

func parseWait(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	var d time.Duration
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		if math.IsNaN(f) || f < 0 {
			return 0, fmt.Errorf("must be 0 or more seconds")
		}
		if f > MaxWait.Seconds() {
			return MaxWait, nil
		}
		d = time.Duration(f * float64(time.Second))
	} else if dd, err := time.ParseDuration(s); err == nil {
		if dd < 0 {
			return 0, fmt.Errorf("must be 0 or more seconds")
		}
		d = dd
	} else {
		return 0, fmt.Errorf("want seconds (20) or a duration (20s, 2m)")
	}
	if d > MaxWait {
		d = MaxWait
	}
	return d, nil
}

func parseSize(s string) (int64, error) {
	m := sizeRe.FindStringSubmatch(strings.ToLower(strings.TrimSpace(s)))
	if m == nil {
		return 0, fmt.Errorf("want a size like 16g, 512m, 2GiB or bytes")
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, err
	}
	mult := map[string]float64{"": 1, "k": 1 << 10, "m": 1 << 20, "g": 1 << 30, "t": 1 << 40}[m[2]]
	v := f * mult
	if v > float64(1<<50) {
		return 0, fmt.Errorf("too large")
	}
	return int64(v), nil
}
