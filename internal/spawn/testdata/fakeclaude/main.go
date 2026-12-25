// Command fakeclaude emulates the parts of `claude` that internal/spawn drives:
//
//	claude --version
//	claude --bg [--name N] [--permission-mode M] [--model M] [--agent A] [--settings F] [--] PROMPT
//	claude --bg --resume UUID MSG
//	claude --bg --resume UUID [flags] -- MSG   (a transcript without a job, as after a move)
//	claude agents --json --all
//	claude stop ID
//	claude rm ID
//
// It follows AGENTS.md: a running session cannot take a resumed message (a COPY is made,
// which the tests count), `claude stop` returns before the process has exited, background
// sessions get a ~/.claude/sessions/<pid>.json and a transcript that ends each turn with a
// {"type":"system","subtype":"turn_duration"} record, and `agents --json` gives no pid or
// status for background sessions (prds/WAVE0.md section 6).
//
// Configuration comes from the environment, so each test has its own world:
//
//	FAKE_STATE          directory for the fake's database, argv log and event log (required)
//	FAKE_CLAUDE_HOME    the ~/.claude equivalent (required)
//	FAKE_VERSION        version printed by --version (default 2.1.339)
//	FAKE_SPAWN_DELAY_MS time `--bg` takes before it prints (default 40)
//	FAKE_TURN_DELAY_MS  time from a prompt to the end of its turn (default 120)
//	FAKE_STOP_LAG_MS    time a stopped process lingers after `claude stop` returns (default 150)
//	FAKE_NO_SESSION_FILE=1  never write sessions/<pid>.json (forces the `claude agents` path)
//	FAKE_AGENTS_DELAY_MS    time `claude agents` takes
//	FAKE_HANG=1         `--bg` hangs forever
//	FAKE_BAD_MODEL      a model name `--bg` rejects with an error exit
//	FAKE_API_ERROR=1    the first turn ends with an API-error reply and no turn_duration
//	FAKE_LISTEN=1       sessions take messages on their socket and record them in the transcript
//	FAKE_STATUS=1       the session file says "idle" when the turn has ended
//	FAKE_REPLY          the final assistant text (default "reply to: <prompt>")
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type rec struct {
	Short   string `json:"short"`
	UUID    string `json:"uuid"`
	Name    string `json:"name"`
	Model   string `json:"model"`
	Agent   string `json:"agent"`
	Cwd     string `json:"cwd"`
	Started int64  `json:"started"`
	PID     int    `json:"pid"`
	Project string `json:"project"`
}

var (
	state = os.Getenv("FAKE_STATE")
	home  = os.Getenv("FAKE_CLAUDE_HOME")
)

func envMS(name string, def int) time.Duration {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return time.Duration(v) * time.Millisecond
	}
	return time.Duration(def) * time.Millisecond
}

func die(code int, f string, a ...any) {
	fmt.Fprintf(os.Stderr, f+"\n", a...)
	os.Exit(code)
}

func main() {
	if state == "" || home == "" {
		die(2, "fakeclaude: FAKE_STATE and FAKE_CLAUDE_HOME are required")
	}
	args := os.Args[1:]
	if len(args) == 0 {
		die(2, "fakeclaude: no arguments")
	}
	switch {
	case args[0] == "__session":
		session(args[1:])
	case args[0] == "--version":
		v := os.Getenv("FAKE_VERSION")
		if v == "" {
			v = "2.1.339"
		}
		fmt.Printf("%s (Claude Code)\n", v)
	case args[0] == "agents":
		agents(args)
	case args[0] == "stop":
		stop(args[1:])
	case args[0] == "rm":
		logArgv("rm", args)
		event("rm " + strings.Join(args[1:], " "))
		if r, ok := byShort(args[1]); ok && !alive(r.PID) { // the transcript stays
			dir := filepath.Join(home, "jobs", r.Short)
			if _, err := os.Stat(filepath.Join(dir, "dirty")); err == nil {
				die(1, "kept %s: its worktree has uncommitted changes", r.Short)
			}
			_ = os.Remove(dbPath(r.UUID))
			_ = os.RemoveAll(dir)
		} else {
			die(1, "no job %s that can be removed", args[1])
		}
	case args[0] == "--bg":
		bg(args)
	default:
		die(2, "fakeclaude: unsupported arguments %q", args)
	}
}

// --- logs -----------------------------------------------------------------------------

func appendLine(path string, line []byte) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		die(3, "fakeclaude: %v", err)
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n')) // one write: atomic with O_APPEND
}

func event(what string) {
	appendLine(filepath.Join(state, "events.log"), []byte(fmt.Sprintf("%d %s", time.Now().UnixNano(), what)))
}

func logArgv(kind string, argv []string) {
	cwd, _ := os.Getwd()
	b, _ := json.Marshal(map[string]any{"kind": kind, "argv": argv, "cwd": cwd,
		"rsap_disable": os.Getenv("RSAP_DISABLE"), "pid": os.Getpid()})
	appendLine(filepath.Join(state, "argv.jsonl"), b)
}

// --- database -------------------------------------------------------------------------

func dbPath(uuid string) string { return filepath.Join(state, "db", uuid+".json") }

func save(r rec) {
	_ = os.MkdirAll(filepath.Join(state, "db"), 0o755)
	b, _ := json.Marshal(r)
	tmp := dbPath(r.UUID) + ".tmp" + strconv.Itoa(os.Getpid())
	_ = os.WriteFile(tmp, b, 0o644)
	_ = os.Rename(tmp, dbPath(r.UUID))
}

func load(uuid string) (rec, bool) {
	var r rec
	b, err := os.ReadFile(dbPath(uuid))
	if err != nil || json.Unmarshal(b, &r) != nil {
		return r, false
	}
	return r, true
}

func loadAll() []rec {
	var out []rec
	m, _ := filepath.Glob(filepath.Join(state, "db", "*.json"))
	for _, p := range m {
		var r rec
		if b, err := os.ReadFile(p); err == nil && json.Unmarshal(b, &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

func byShort(short string) (rec, bool) {
	for _, r := range loadAll() {
		if r.Short == short || strings.HasPrefix(r.UUID, short) {
			return r, true
		}
	}
	return rec{}, false
}

func alive(pid int) bool {
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		return false
	}
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		if i := strings.LastIndexByte(string(b), ')'); i >= 0 && i+2 < len(b) && b[i+2] == 'Z' {
			return false
		}
	}
	return true
}

func newUUID() string {
	f, _ := os.Open("/dev/urandom")
	defer f.Close()
	b := make([]byte, 16)
	_, _ = f.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// --- claude --bg ----------------------------------------------------------------------

func bg(args []string) {
	var name, model, agent, mode, resume, prompt string
	rest := args[1:]
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		next := func() string {
			if i+1 >= len(rest) {
				die(2, "fakeclaude: %s needs a value", a)
			}
			i++
			return rest[i]
		}
		switch a {
		case "--name":
			name = next()
		case "--settings":
			next()
		case "--permission-mode":
			mode = next()
		case "--model":
			model = next()
		case "--agent":
			agent = next()
		case "--resume":
			resume = next()
		case "--":
			prompt = strings.Join(rest[i+1:], " ")
			i = len(rest)
		default:
			if strings.HasPrefix(a, "--") {
				die(2, "fakeclaude: unknown flag %s", a)
			}
			prompt = a
		}
	}
	if os.Getenv("FAKE_HANG") == "1" {
		logArgv("spawn-hang", args)
		time.Sleep(time.Hour)
	}
	if resume == "" {
		event("spawn-start " + name)
	}
	time.Sleep(envMS("FAKE_SPAWN_DELAY_MS", 40))

	if resume != "" {
		logArgv("resume", args)
		old, ok := load(resume)
		if !ok {
			m, _ := filepath.Glob(filepath.Join(home, "projects", "*", resume+".jsonl"))
			if len(m) == 0 {
				die(1, "No conversation found with session ID: %s", resume)
			}
			cwd, _ := os.Getwd()
			old = rec{UUID: resume, Short: resume[:8], Name: name, Model: model, Agent: agent, Cwd: cwd,
				Started: time.Now().UnixMilli(), Project: filepath.Base(filepath.Dir(m[0]))}
			save(old)
			saveJob(old.Short, name, mode, model, agent)
			name = ""
		}
		if alive(old.PID) || name != "" { // running, or flags for a job that exists
			// AGENTS.md: a RUNNING session cannot take a resumed message; claude starts a COPY.
			event("copy-created from " + old.Short)
			cp := old
			cp.UUID, cp.Name = newUUID(), old.Name+" (copy)"
			cp.Short = cp.UUID[:8]
			save(cp)
			launch(cp, prompt, false)
			fmt.Printf("started a copy · %s\n", cp.Short)
			return
		}
		event("resume " + old.Short + " old-alive=false")
		launch(old, prompt, true)
		fmt.Printf("backgrounded · %s\n", old.Short)
		return
	}

	logArgv("spawn", args)
	if bad := os.Getenv("FAKE_BAD_MODEL"); bad != "" && model == bad {
		event("spawn-end " + name)
		die(1, "There's an issue with the selected model (%s). It may not exist or you may not have access to it.", model)
	}
	cwd, _ := os.Getwd()
	r := rec{UUID: newUUID(), Name: name, Model: model, Agent: agent, Cwd: cwd,
		Started: time.Now().UnixMilli(), Project: "-fake-" + strconv.Itoa(os.Getpid())}
	r.Short = r.UUID[:8]
	save(r)
	saveJob(r.Short, name, mode, model, agent)
	launch(r, prompt, false)
	event("spawn-end " + name)
	fmt.Printf("backgrounded · %s\n", r.Short)
}

// saveJob writes what Claude Code remembers of a job's flags.
func saveJob(short, name, mode, model, agent string) {
	flags := []string{}
	for _, f := range [][2]string{{"--name", name}, {"--permission-mode", mode}, {"--model", model}, {"--agent", agent}} {
		if f[1] != "" {
			flags = append(flags, f[0], f[1])
		}
	}
	dir := filepath.Join(home, "jobs", short)
	_ = os.MkdirAll(dir, 0o755)
	b, _ := json.Marshal(map[string]any{"respawnFlags": flags})
	_ = os.WriteFile(filepath.Join(dir, "state.json"), b, 0o644)
}

// launch starts the long-lived fake session process, detached from our stdio.
func launch(r rec, prompt string, resumed bool) {
	cmd := exec.Command(os.Args[0], "__session", r.UUID, strconv.FormatBool(resumed))
	cmd.Env = append(os.Environ(), "FAKE_PROMPT="+prompt)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		die(3, "fakeclaude: %v", err)
	}
	r.PID = cmd.Process.Pid
	save(r)
	_ = cmd.Process.Release()
	// Do not return before the session has registered itself, as claude --bg does.
	for i := 0; i < 200; i++ {
		if os.Getenv("FAKE_NO_SESSION_FILE") == "1" {
			break
		}
		if _, err := os.Stat(filepath.Join(home, "sessions", strconv.Itoa(r.PID)+".json")); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// --- the session process --------------------------------------------------------------

func session(args []string) {
	uuid := args[0]
	r, ok := load(uuid)
	if !ok {
		die(1, "no such session %s", uuid)
	}
	pid := os.Getpid()
	r.PID = pid
	save(r)
	prompt := os.Getenv("FAKE_PROMPT")
	os.Unsetenv("FAKE_PROMPT")

	tdir := filepath.Join(home, "projects", r.Project)
	_ = os.MkdirAll(tdir, 0o755)
	tpath := filepath.Join(tdir, uuid+".jsonl")
	var mu sync.Mutex
	write := func(v map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		b, _ := json.Marshal(v)
		appendLine(tpath, b)
	}

	if os.Getenv("FAKE_LISTEN") == "1" {
		ln, err := net.Listen("unix", filepath.Join(state, "sock-"+strconv.Itoa(pid)+".sock"))
		if err != nil {
			die(3, "fakeclaude: %v", err)
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				b, _ := io.ReadAll(c)
				c.Close()
				if len(b) == 0 { // only a look whether somebody listens
					continue
				}
				write(map[string]any{"type": "user", "sessionId": uuid, "message": map[string]any{"role": "user", "content": string(b)}})
				write(map[string]any{"type": "system", "subtype": "turn_duration", "sessionId": uuid})
			}
		}()
	}

	sfile := filepath.Join(home, "sessions", strconv.Itoa(pid)+".json")
	status := func(st string) {
		_ = os.MkdirAll(filepath.Dir(sfile), 0o755)
		b, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": uuid, "cwd": r.Cwd,
			"startedAt": r.Started, "kind": "bg", "name": r.Name, "status": st,
			"messagingSocketPath": filepath.Join(state, "sock-"+strconv.Itoa(pid)+".sock"),
			"updatedAt":           time.Now().UnixMilli(), "version": "2.1.339"})
		tmp := sfile + ".tmp"
		_ = os.WriteFile(tmp, b, 0o644)
		_ = os.Rename(tmp, sfile)
	}
	if os.Getenv("FAKE_NO_SESSION_FILE") != "1" {
		status("busy")
	}

	if args[1] == "false" && r.Agent != "" {
		write(map[string]any{"type": "agent-setting", "agentSetting": r.Agent, "sessionId": uuid})
	}
	write(map[string]any{"type": "user", "sessionId": uuid,
		"message": map[string]any{"role": "user", "content": prompt}})

	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-term
		// `claude stop` returns before the process has exited.
		time.Sleep(envMS("FAKE_STOP_LAG_MS", 150))
		_ = os.Remove(sfile)
		event("exit " + r.Short)
		os.Exit(0)
	}()

	time.Sleep(envMS("FAKE_TURN_DELAY_MS", 120))
	if os.Getenv("FAKE_API_ERROR") == "1" {
		// A turn the API refused: an error reply and NO turn_duration record.
		write(map[string]any{"type": "assistant", "isApiErrorMessage": true, "sessionId": uuid,
			"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text",
				"text": "There's an issue with the selected model (" + r.Model + "). It may not exist or you may not have access to it."}}}})
		select {}
	}
	reply := os.Getenv("FAKE_REPLY")
	if reply == "" {
		reply = "reply to: " + prompt
	}
	asst := map[string]any{"type": "assistant", "sessionId": uuid,
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "thinking", "thinking": "hmm"},
			map[string]any{"type": "text", "text": "working..."},
			map[string]any{"type": "tool_use", "name": "Noop", "input": map[string]any{}},
		}}}
	if r.Model != "" {
		asst["requestedModel"] = r.Model
	}
	write(asst)
	final := map[string]any{"type": "assistant", "sessionId": uuid,
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": reply}}}}
	if r.Model != "" {
		final["requestedModel"] = r.Model
	}
	write(final)
	write(map[string]any{"type": "system", "subtype": "turn_duration", "durationMs": 120,
		"messageCount": 3, "sessionKind": "bg", "sessionId": uuid, "isMeta": false})
	if os.Getenv("FAKE_STATUS") == "1" {
		status("idle")
	}
	event("turn-done " + r.Short)
	select {}
}

// --- claude agents / stop -------------------------------------------------------------

func agents(args []string) {
	logArgv("agents", args)
	event("agents")
	time.Sleep(envMS("FAKE_AGENTS_DELAY_MS", 0))
	out := []map[string]any{}
	for _, r := range loadAll() {
		st := "done"
		if alive(r.PID) {
			st = "running"
		}
		// The recorded shape of a background entry (internal/spawn/golden/agents-json.json):
		// no pid, no status.
		out = append(out, map[string]any{"id": r.Short, "cwd": r.Cwd, "kind": "background",
			"startedAt": r.Started, "sessionId": r.UUID, "name": r.Name, "state": st})
	}
	b, _ := json.MarshalIndent(out, "", " ")
	fmt.Println(string(b))
}

func stop(args []string) {
	logArgv("stop", append([]string{"stop"}, args...))
	if len(args) != 1 {
		die(2, "usage: claude stop <id>")
	}
	r, ok := byShort(args[0])
	if !ok {
		die(1, "no such session: %s", args[0])
	}
	event("stop " + r.Short)
	if alive(r.PID) {
		_ = syscall.Kill(r.PID, syscall.SIGTERM)
	}
}
