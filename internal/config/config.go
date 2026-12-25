// Package config is RSAP_HOME/config.toml (PRD-16 P16-R4): every setting the daemon and the CLI
// read, its default, its environment override RSAP_<SECTION>_<KEY>, and where the value in force
// came from. Unknown sections and keys are errors that name the line, so a typo is caught.
//
// Precedence, lowest first: the default, the legacy RSAP_HOME/config.json (observability keys
// only), config.toml, the environment. The variables RSAP used before config.toml existed
// (RSAP_MACHINE, RSAP_TAGS, RSAP_CLAUDE, RSAP_MAX_ENTITIES, RSAP_REPO) still work; the canonical
// name wins when both are set.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// Kind is the type of a setting's value.
type Kind int

const (
	String Kind = iota
	Int
	Bool
	List // array of strings in the file, comma-separated in the environment
)

func (k Kind) String() string {
	switch k {
	case Int:
		return "integer"
	case Bool:
		return "boolean"
	case List:
		return "list of strings"
	}
	return "string"
}

// Def describes one setting.
type Def struct {
	Section, Key string
	Kind         Kind
	Default      string   // as text: "" for an empty string or list; "0"; "false"
	Legacy       []string // older environment names, still honoured
	Hot          bool     // applied by SIGHUP or `rsap config reload` without a restart
	Meaning      string
	check        func(string) error
}

// Name is "section.key".
func (d Def) Name() string { return d.Section + "." + d.Key }

// Env is the canonical environment variable, RSAP_<SECTION>_<KEY>.
func (d Def) Env() string {
	return "RSAP_" + strings.ToUpper(d.Section) + "_" + strings.ToUpper(d.Key)
}

// Defs is every setting config.toml may hold, in display order. RSAP_HOME is not one: it says
// where config.toml is.
var Defs = []Def{
	{Section: "machine", Key: "name", Legacy: []string{"RSAP_MACHINE"}, Meaning: "this machine's name (default: the mesh identity, else the hostname)"},
	{Section: "machine", Key: "tags", Kind: List, Legacy: []string{"RSAP_TAGS"}, Meaning: "tags this machine advertises (spawn --tag)"},
	{Section: "claude", Key: "bin", Default: "claude", Legacy: []string{"RSAP_CLAUDE"}, Meaning: "the claude binary sessions are started with (default: from PATH)"},
	{Section: "claude", Key: "home", Meaning: "Claude Code's home: session files, transcripts (default: ~/.claude)"},
	{Section: "agents", Key: "codex", Meaning: "the codex program for RemoteCodexSession and `rsap spawn --with codex` (default: from PATH; off: do not use it)"},
	{Section: "agents", Key: "fdx", Meaning: "the same for fdx"},
	{Section: "agents", Key: "onlybash", Meaning: "the same for onlybash"},
	{Section: "agents", Key: "opencode", Meaning: "the same for OpenCode"},
	{Section: "hook", Key: "addr", Default: "127.0.0.1:47318", Meaning: "loopback address of the PreToolUse http hook"},
	{Section: "limits", Key: "max_entities", Kind: Int, Default: "20000", Legacy: []string{"RSAP_MAX_ENTITIES"}, Hot: true, Meaning: "spawns are refused once the mesh holds this many sessions", check: positive},
	{Section: "spool", Key: "min_free", Kind: Int, Default: "536870912", Hot: true, Meaning: "bytes of free disk below which the spool refuses messages", check: positive},
	{Section: "delivery", Key: "interval", Default: "1.2s", Hot: true, Meaning: "least time between two messages written to one session; what waits is merged into one (0s: write at once, never merge)", check: duration(0)},
	{Section: "delivery", Key: "max_batch_bytes", Kind: Int, Default: "65536", Hot: true, Meaning: "largest merged message", check: positive},
	{Section: "delivery", Key: "inbox_max", Kind: Int, Default: "1000", Hot: true, Meaning: "messages that may wait for one session before more are refused", check: positive},
	{Section: "delivery", Key: "receipt_ttl", Default: "24h", Hot: true, Meaning: "how long `rsap msg` remembers what became of a message", check: duration(time.Second)},
	{Section: "mesh", Key: "reach_every", Default: "10m", Meaning: "how often two machines are asked to dial this one back; when they cannot, it becomes outbound-only (0s: never)", check: duration(0)},
	{Section: "spawn", Key: "max_depth", Kind: Int, Default: "3", Meaning: "how deep sessions may start sessions (1: only sessions you started yourself may)", check: positive},
	{Section: "spawn", Key: "max_tree", Kind: Int, Default: "16", Meaning: "live sessions started by spawned sessions, per tree", check: positive},
	{Section: "spawn", Key: "max_tree_total", Kind: Int, Default: "64", Meaning: "the same over a tree's life, ended sessions included", check: positive},
	{Section: "session", Key: "default_timeout", Default: "0", Hot: true, Meaning: "stop new sessions this long after they were started, like spawn --timeout (0: never)", check: span},
	{Section: "session", Key: "default_idle_stop", Default: "0", Hot: true, Meaning: "stop new sessions after this long without work, like spawn --idle-stop; a message wakes them (0: never)", check: span},
	{Section: "session", Key: "max_running", Kind: Int, Default: "0", Hot: true, Meaning: "sessions started by RSAP that may run here at once: one more stops the one idle longest, or is refused (0: no limit)", check: notNegative},
	{Section: "session", Key: "gc_after", Default: "0", Hot: true, Meaning: "once a day, run `rsap gc` for sessions stopped longer than this, such as 14d (0: never)", check: span},
	{Section: "inspect", Key: "raw", Kind: Bool, Default: "false", Hot: true, Meaning: "other machines may read the transcripts of this machine's sessions unredacted, with `rsap log --raw`; its own user always may"},
	{Section: "inspect", Key: "stuck_after", Default: "10m", Hot: true, Meaning: "a session that has written nothing for so long in the middle of a turn is marked in `rsap ls`, and its parent is told once; nothing is stopped (0: never)", check: span},
	{Section: "inspect", Key: "max_streams", Kind: Int, Default: "32", Hot: true, Meaning: "transcripts of this machine that `rsap log -f` may follow at once", check: positive},
	{Section: "workspace", Key: "max_bytes", Kind: Int, Default: "536870912", Hot: true, Meaning: "largest hand-off, fetch, copy or move of files; both machines check", check: positive},
	{Section: "workspace", Key: "cache_bytes", Kind: Int, Default: "2147483648", Hot: true, Meaning: "repository history kept from earlier hand-offs, so that the next one is small", check: positive},
	{Section: "workspace", Key: "exclude", Kind: List, Default: ".env,*.pem,*.key,id_rsa*,id_dsa*,id_ecdsa*,id_ed25519*", Hot: true, Meaning: "file names (patterns) that never leave this machine in a hand-off, fetch, directory copy or move", check: patterns},
	{Section: "mcp", Key: "enabled", Kind: Bool, Default: "true", Meaning: "`rsap mcp` offers its tools to Claude Code sessions; read when a session starts"},
	{Section: "ssh", Key: "binary", Default: "ssh", Meaning: "the ssh client"},
	{Section: "ssh", Key: "allow_adhoc", Kind: Bool, Default: "false", Meaning: "Agent calls may name any ssh://[user@]host, not only registered hosts: a model can then reach every machine your keys open"},
	{Section: "ssh", Key: "connect_timeout", Default: "10s", Meaning: "how long ssh may take to connect", check: duration(time.Second)},
	{Section: "ssh", Key: "guest_idle_exit", Default: "30m", Meaning: "a guest on an SSH host ends after this long without sessions and without its sponsor (0s: never)", check: duration(0)},
	{Section: "link", Key: "weight_reg", Kind: Int, Default: "1", Hot: true, Meaning: "frames of registry updates per round when every class has frames queued (1 to 16)", check: weight},
	{Section: "link", Key: "weight_msg", Kind: Int, Default: "4", Hot: true, Meaning: "frames of messages per round (1 to 16)", check: weight},
	{Section: "link", Key: "weight_rpc", Kind: Int, Default: "2", Hot: true, Meaning: "frames of spawn/stop calls per round (1 to 16)", check: weight},
	{Section: "link", Key: "weight_bulk", Kind: Int, Default: "1", Hot: true, Meaning: "frames of bulk transfers per round (1 to 16)", check: weight},
	{Section: "log", Key: "level", Default: "info", Hot: true, Meaning: "debug, info, warn or error", check: logLevel},
	{Section: "log", Key: "payloads", Kind: Bool, Default: "false", Hot: true, Meaning: "log message bodies and prompts (a debug switch: keep it off)"},
	{Section: "obs", Key: "off", Kind: Bool, Default: "false", Meaning: "no metrics or trace events (measures what observability costs)"},
	{Section: "metrics", Key: "port", Kind: Int, Default: "0", Meaning: "serve Prometheus metrics on this port (0: off)", check: port},
	{Section: "metrics", Key: "addr", Default: "127.0.0.1", Meaning: "address of the metrics endpoint (not loopback: bearer token required)"},
	{Section: "otel", Key: "endpoint", Meaning: "OTLP/HTTP JSON traces endpoint (empty: off)"},
	{Section: "upgrade", Key: "repo", Default: "jymchng/remote-subagent-plugin", Legacy: []string{"RSAP_REPO"}, Meaning: "GitHub repository `rsap upgrade` downloads from"},
}

func positive(s string) error {
	if n, _ := strconv.ParseInt(s, 10, 64); n <= 0 {
		return errors.New("must be greater than 0")
	}
	return nil
}

func notNegative(s string) error {
	if n, _ := strconv.ParseInt(s, 10, 64); n < 0 {
		return errors.New("must be 0 or more")
	}
	return nil
}

// span is a length of time that may also be given in days and weeks.
func span(s string) error {
	d, err := entity.ParseSpan(s)
	if err == nil && d > 0 && d < time.Second {
		err = errors.New("must be at least 1s, or 0")
	}
	return err
}

func patterns(s string) error {
	for _, p := range splitList(s) {
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("%q is not a file name pattern", p)
		}
	}
	return nil
}

func duration(least time.Duration) func(string) error {
	return func(s string) error {
		d, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("%q is not a duration such as 1.2s or 24h", s)
		}
		if d < least {
			return fmt.Errorf("must be at least %v", least)
		}
		return nil
	}
}

func weight(s string) error {
	if n, _ := strconv.ParseInt(s, 10, 64); n < 1 || n > 16 {
		return errors.New("must be 1 to 16")
	}
	return nil
}

func port(s string) error {
	if n, _ := strconv.ParseInt(s, 10, 64); n < 0 || n > 65535 {
		return errors.New("must be 0 to 65535")
	}
	return nil
}

func logLevel(s string) error {
	switch strings.ToLower(s) {
	case "debug", "info", "warn", "warning", "error":
		return nil
	}
	return errors.New("must be debug, info, warn or error")
}

// Lookup returns the definition of "section.key".
func Lookup(name string) (Def, bool) {
	for _, d := range Defs {
		if d.Name() == name {
			return d, true
		}
	}
	return Def{}, false
}

// Value is one setting as resolved.
type Value struct {
	Def
	Text   string // the value, as text (a list is comma-separated)
	Source string // "default", "file" or "env"
	Origin string // "config.toml:12", "config.json" or the variable's name; "" for a default
}

// Settings is every setting, resolved.
type Settings struct {
	Home   string
	values map[string]Value
}

// File is RSAP_HOME/config.toml.
func File(home string) string { return filepath.Join(home, "config.toml") }

// LegacyFile is RSAP_HOME/config.json, the observability settings from before config.toml.
func LegacyFile(home string) string { return filepath.Join(home, "config.json") }

// Error is a problem in config.toml or the environment. Line is 0 for the environment or a
// file that cannot be read.
type Error struct {
	File string
	Line int
	Msg  string
}

func (e *Error) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("%s:%d: %s", e.File, e.Line, e.Msg)
	}
	if e.File != "" {
		return e.File + ": " + e.Msg
	}
	return e.Msg
}

// Load resolves every setting for home with the process environment. On an error it still
// returns usable settings: those it could resolve, defaults for the rest.
func Load(home string) (*Settings, error) {
	return LoadEnv(home, os.LookupEnv)
}

// LoadEnv is Load with a given environment.
func LoadEnv(home string, getenv func(string) (string, bool)) (*Settings, error) {
	s := &Settings{Home: home, values: make(map[string]Value, len(Defs))}
	for _, d := range Defs {
		s.values[d.Name()] = Value{Def: d, Text: d.Default, Source: "default"}
	}
	var errs []error
	if err := s.loadLegacy(); err != nil {
		errs = append(errs, err)
	}
	if err := s.loadFile(); err != nil {
		errs = append(errs, err)
	}
	for _, d := range Defs {
		for _, name := range append([]string{d.Env()}, d.Legacy...) {
			v, ok := getenv(name)
			if !ok || strings.TrimSpace(v) == "" {
				continue
			}
			v = strings.TrimSpace(v)
			if d.Kind == List {
				v = strings.Join(splitList(v), ",")
			}
			if err := validate(d, v); err != nil {
				errs = append(errs, &Error{Msg: fmt.Sprintf("%s=%q: %v", name, v, err)})
				break
			}
			s.values[d.Name()] = Value{Def: d, Text: normalise(d, v), Source: "env", Origin: name}
			break
		}
	}
	return s, errors.Join(errs...)
}

// loadLegacy reads the observability keys of config.json (obs.Config's format).
func (s *Settings) loadLegacy() error {
	f := LegacyFile(s.Home)
	b, err := os.ReadFile(f)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &Error{File: f, Msg: err.Error()}
	}
	var j struct {
		LogLevel    *string `json:"log_level"`
		LogPayloads *bool   `json:"log_payloads"`
		MetricsPort *int    `json:"metrics_port"`
		MetricsAddr *string `json:"metrics_addr"`
		OTel        struct {
			Endpoint *string `json:"endpoint"`
		} `json:"otel"`
	}
	if err := json.Unmarshal(b, &j); err != nil {
		return &Error{File: f, Msg: err.Error()}
	}
	set := func(name, v string) error {
		d, _ := Lookup(name)
		if err := validate(d, v); err != nil {
			return &Error{File: f, Msg: fmt.Sprintf("%s: %v", name, err)}
		}
		s.values[name] = Value{Def: d, Text: normalise(d, v), Source: "file", Origin: "config.json"}
		return nil
	}
	var errs []error
	if j.LogLevel != nil && *j.LogLevel != "" {
		errs = append(errs, set("log.level", *j.LogLevel))
	}
	if j.LogPayloads != nil {
		errs = append(errs, set("log.payloads", strconv.FormatBool(*j.LogPayloads)))
	}
	if j.MetricsPort != nil {
		errs = append(errs, set("metrics.port", strconv.Itoa(*j.MetricsPort)))
	}
	if j.MetricsAddr != nil && *j.MetricsAddr != "" {
		errs = append(errs, set("metrics.addr", *j.MetricsAddr))
	}
	if j.OTel.Endpoint != nil {
		errs = append(errs, set("otel.endpoint", *j.OTel.Endpoint))
	}
	return errors.Join(errs...)
}

func (s *Settings) loadFile() error {
	f := File(s.Home)
	b, err := os.ReadFile(f)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &Error{File: f, Msg: err.Error()}
	}
	entries, err := parse(f, string(b))
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		d, ok := Lookup(e.section + "." + e.key)
		if !ok {
			msg := fmt.Sprintf("unknown key %q in [%s]", e.key, e.section)
			if !knownSection(e.section) {
				msg = fmt.Sprintf("unknown section [%s]", e.section)
			}
			if hint := suggest(e.section, e.key); hint != "" {
				msg += fmt.Sprintf(" (did you mean %s?)", hint)
			}
			errs = append(errs, &Error{File: f, Line: e.line, Msg: msg})
			continue
		}
		v, err := e.val.as(d.Kind)
		if err == nil {
			err = validate(d, v)
		}
		if err != nil {
			errs = append(errs, &Error{File: f, Line: e.line, Msg: fmt.Sprintf("%s: %v", d.Name(), err)})
			continue
		}
		s.values[d.Name()] = Value{Def: d, Text: normalise(d, v), Source: "file", Origin: fmt.Sprintf("config.toml:%d", e.line)}
	}
	return errors.Join(errs...)
}

func knownSection(sec string) bool {
	for _, d := range Defs {
		if d.Section == sec {
			return true
		}
	}
	return false
}

// suggest names the defined setting closest to a misspelt one, or "".
func suggest(sec, key string) string {
	best, bestD := "", 3
	for _, d := range Defs {
		n := editDistance(sec+"."+key, d.Name())
		if n < bestD {
			best, bestD = d.Name(), n
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			c := 1
			if a[i-1] == b[j-1] {
				c = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+c)
		}
		prev = cur
	}
	return prev[len(b)]
}

func validate(d Def, v string) error {
	switch d.Kind {
	case Int:
		if _, err := strconv.ParseInt(strings.ReplaceAll(v, "_", ""), 10, 64); err != nil {
			return fmt.Errorf("%q is not an integer", v)
		}
	case Bool:
		if _, err := strconv.ParseBool(v); err != nil {
			return fmt.Errorf("%q is not true or false", v)
		}
	}
	if d.check != nil {
		return d.check(normalise(d, v))
	}
	return nil
}

func normalise(d Def, v string) string {
	switch d.Kind {
	case Int:
		n, _ := strconv.ParseInt(strings.ReplaceAll(v, "_", ""), 10, 64)
		return strconv.FormatInt(n, 10)
	case Bool:
		b, _ := strconv.ParseBool(v)
		return strconv.FormatBool(b)
	case String:
		if d.Name() == "log.level" {
			v = strings.ToLower(v)
			if v == "warning" {
				v = "warn"
			}
		}
	}
	return v
}

func splitList(v string) []string {
	var out []string
	for _, t := range strings.Split(v, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// Get returns a setting by "section.key". It panics on a name that is not defined: that is a
// programming error, caught by any test that reaches it.
func (s *Settings) Get(name string) Value {
	v, ok := s.values[name]
	if !ok {
		panic("config: no setting " + name)
	}
	return v
}

// String is the value of a string setting.
func (s *Settings) String(name string) string { return s.Get(name).Text }

// Int is the value of an integer setting.
func (s *Settings) Int(name string) int64 {
	n, _ := strconv.ParseInt(s.Get(name).Text, 10, 64)
	return n
}

// Duration is the value of a setting checked to be a duration.
func (s *Settings) Duration(name string) time.Duration {
	d, err := time.ParseDuration(s.Get(name).Text)
	if err != nil {
		d, _ = entity.ParseSpan(s.Get(name).Text)
	}
	return d
}

// Bool is the value of a boolean setting.
func (s *Settings) Bool(name string) bool {
	b, _ := strconv.ParseBool(s.Get(name).Text)
	return b
}

// List is the value of a list setting.
func (s *Settings) List(name string) []string { return splitList(s.Get(name).Text) }

// All is every setting in display order.
func (s *Settings) All() []Value {
	out := make([]Value, 0, len(Defs))
	for _, d := range Defs {
		out = append(out, s.values[d.Name()])
	}
	return out
}

// With returns a copy of s in which the settings for which keepOld is true have their value
// from old.
func (s *Settings) With(old *Settings, keepOld func(Value) bool) *Settings {
	n := &Settings{Home: s.Home, values: make(map[string]Value, len(s.values))}
	for k, v := range s.values {
		if keepOld(v) {
			v = old.values[k]
		}
		n.values[k] = v
	}
	return n
}

// Change is one setting whose value differs between two loads.
type Change struct {
	Name string `json:"name"`
	From string `json:"from"`
	To   string `json:"to"`
	Hot  bool   `json:"hot"`
}

// Diff lists the settings whose value differs from old to s, in display order.
func (s *Settings) Diff(old *Settings) []Change {
	var out []Change
	for _, d := range Defs {
		a, b := old.values[d.Name()].Text, s.values[d.Name()].Text
		if a != b {
			out = append(out, Change{Name: d.Name(), From: a, To: b, Hot: d.Hot})
		}
	}
	return out
}

// Example is a commented config.toml with every setting at its default.
func Example() string {
	var b strings.Builder
	b.WriteString("# RSAP_HOME/config.toml. Every key is optional; an unknown key is an error.\n")
	b.WriteString("# The environment overrides the file: RSAP_<SECTION>_<KEY>.\n")
	secs := map[string]bool{}
	var order []string
	for _, d := range Defs {
		if !secs[d.Section] {
			secs[d.Section] = true
			order = append(order, d.Section)
		}
	}
	for _, sec := range order {
		fmt.Fprintf(&b, "\n[%s]\n", sec)
		for _, d := range Defs {
			if d.Section != sec {
				continue
			}
			hot := ""
			if d.Hot {
				hot = " (reloads on SIGHUP)"
			}
			fmt.Fprintf(&b, "# %s%s. %s\n", d.Meaning, hot, d.Env())
			fmt.Fprintf(&b, "# %s = %s\n", d.Key, literal(d, d.Default))
		}
	}
	return b.String()
}

func literal(d Def, v string) string {
	switch d.Kind {
	case Int, Bool:
		return v
	case List:
		parts := splitList(v)
		for i, p := range parts {
			parts[i] = strconv.Quote(p)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return strconv.Quote(v)
}
