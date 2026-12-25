package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/router"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
	"github.com/jymchng/remote-subagent-plugin/internal/sshhost"
)

// listenAdmin binds the admin UDS (0600). A live socket means another daemon is running
// (PRD-02 P02-R1); a stale file is replaced.
// probeAdmin fails when another daemon already serves path (P02-R1). It does not create anything.
func probeAdmin(path string) error {
	if c, err := net.DialTimeout("unix", path, 500*time.Millisecond); err == nil {
		c.Close()
		return fmt.Errorf("daemon: %s is already served by another rsap daemon", path)
	}
	return nil
}

func listenAdmin(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if c, err := net.DialTimeout("unix", path, 500*time.Millisecond); err == nil {
		c.Close()
		return nil, fmt.Errorf("daemon: %s is already served by another rsap daemon", path)
	}
	_ = os.Remove(path)
	old := umask(0o177)
	ln, err := net.Listen("unix", path)
	umask(old)
	if err != nil {
		return nil, err
	}
	return ln, nil
}

// Wire types of the admin protocol: one JSON request line, one JSON reply line.

// StatusSchemaVersion is Status's schema_version (docs/schemas/status.schema.json).
const StatusSchemaVersion = 1

type Status struct {
	SchemaVersion int     `json:"schema_version"`
	Running       bool    `json:"running"`
	Machine       string  `json:"machine"`
	PID           int     `json:"pid"`
	UptimeSeconds int64   `json:"uptime_seconds"`
	HookURL       string  `json:"hook_url"`
	Sessions      int     `json:"sessions"`
	Spawned       int     `json:"spawned"`
	Claude        string  `json:"claude,omitempty"` // "" when `claude` was not found
	Inventory     string  `json:"inventory,omitempty"`
	Reachable     string  `json:"reachable,omitempty"`        // can other machines dial this one: yes, no or unknown; only in a mesh
	CertExpires   string  `json:"cert_expires,omitempty"`     // only in a mesh
	CertError     string  `json:"cert_renew_error,omitempty"` // why the last renewal attempt failed
	Alerts        []Alert `json:"alerts,omitempty"`           // PRD-18 P18-R9
	Health        *Health `json:"health,omitempty"`
	LogLevel      string  `json:"log_level,omitempty"`
	MetricsAddr   string  `json:"metrics_addr,omitempty"` // "" when the metrics endpoint is off
}

type Listed struct {
	ID      string `json:"id"`
	Alias   string `json:"alias"`
	Role    string `json:"role"`
	Label   string `json:"label"`
	Status  string `json:"status"`
	Address string `json:"address"`          // "uds:<peer socket>"
	Parent  string `json:"parent,omitempty"` // the session that started it
	Root    string `json:"root,omitempty"`   // the top of its spawn tree (PRD-29)
	Depth   int    `json:"depth,omitempty"`
	With    string `json:"with,omitempty"` // the coding agent, when it is not Claude Code

	// What ends it by itself (PRD-26), when it was asked for and its machine has answered.
	TimeoutAt  *time.Time `json:"timeout_at,omitempty"`
	IdleStop   string     `json:"idle_stop,omitempty"`
	IdleStopAt *time.Time `json:"idle_stop_at,omitempty"` // missing while it works
	TurnsLeft  *int       `json:"turns_left,omitempty"`
	Refuses    string     `json:"refuses,omitempty"` // it takes no more messages, and why
}

type ListReply struct {
	Entities []Listed `json:"entities"`
}

type SendReply struct {
	Result string `json:"result"`
	MsgID  string `json:"msg_id,omitempty"` // for `rsap msg`
	Error  string `json:"error,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// adminRequest is the union of every admin request line. Fields not used by an op are zero.
type adminRequest struct {
	Op   string `json:"op"`
	To   string `json:"to"`
	Text string `json:"text"`

	// spawn
	Prompt  string   `json:"prompt"`
	Alias   string   `json:"alias"`
	Model   string   `json:"model"`
	Mode    string   `json:"mode"`
	Agent   string   `json:"agent"`
	Cwd     string   `json:"cwd"`
	Machine string   `json:"machine"`
	Wait    float64  `json:"wait"`   // seconds to wait for the first reply, 0 = return at once
	Remote  bool     `json:"remote"` // spawn on a mesh machine (Machine, or auto)
	MinRAM  string   `json:"min_ram"`
	MinDisk string   `json:"min_disk"`
	Tags    []string `json:"tags"`
	Exclude []string `json:"exclude"`
	// CallerSession is CLAUDE_CODE_SESSION_ID of the shell `rsap spawn` ran in: a session that uses the command is held
	// to the same limits as one that calls the Agent tool (PRD-29).
	CallerSession string `json:"caller_session"`
	// CallerID is a session of this machine that rsap mcp has identified (whoami): the message or spawn is its own. Tool
	// and Input tell whoami which call of a shared MCP server it is about.
	CallerID      string          `json:"caller_id"`
	Tool          string          `json:"tool"`
	Input         json.RawMessage `json:"input"`
	AllowSpawn    int             `json:"allow_spawn"`
	With          string          `json:"with"` // spawn: the coding agent, "" for Claude Code
	Notify        string          `json:"notify"`
	Worktree      string          `json:"worktree"`
	Repo          string          `json:"repo"`           // spawn: the repository to hand over; fetch: the one to fetch into
	RepoUntracked bool            `json:"repo_untracked"` // spawn
	Branch        string          `json:"branch"`         // fetch
	Path          string          `json:"path"`           // cp: in the session's directory
	Local         string          `json:"local"`          // cp: on this machine, absolute
	Upload        bool            `json:"upload"`         // cp: from Local to Path

	// result, wait
	Addrs []string `json:"addrs"`
	Any   bool     `json:"any"`
	After int      `json:"after"`

	// stop, spool purge
	DryRun bool `json:"dry_run"` // resolve and check only
	Tree   bool `json:"tree"`    // stop: the session and all below it
	Force  bool `json:"force"`   // stop, for the session CallerID: also members of a group that it did not start

	// alias, spool: the subcommand; spool purge --all
	Sub string `json:"sub"`
	All bool   `json:"all"`

	// observability: log-level, trace, pprof
	Level   string  `json:"level"`
	ID      string  `json:"id"`
	N       int     `json:"n"`   // msg: at most this many
	TTL     int     `json:"ttl"` // join_at: seconds
	Profile string  `json:"profile"`
	Seconds float64 `json:"seconds"`

	// ssh, spawn (PRD-35)
	Host      *sshhost.Host `json:"host"`       // ssh add
	AgentSock string        `json:"agent_sock"` // the caller's SSH_AUTH_SOCK

	// PRD-26: flags as they were typed; spawn, policy
	Timeout  string   `json:"timeout"`
	IdleStop string   `json:"idle_stop"`
	MaxTurns string   `json:"max_turns"`
	Older    string   `json:"older_than"` // gc
	Ignored  bool     `json:"ignored"`    // gc: files that Git ignores may be lost
	Policies bool     `json:"policies"`   // ls: with the deadlines
	Fan      hook.Fan `json:"fan"`        // spawn: several at once (PRD-30)

	Keep bool `json:"keep"` // stop: the work dir is not for gc to delete
}

// serveAdmin accepts requests from the `rsap` CLI and from `rsap hook <event>` (PRD-14
// P14-R2a: SessionStart is command-only, so it always arrives here).
func (d *Daemon) serveAdmin(ctx context.Context) {
	for {
		c, err := d.adminLn.Accept()
		if err != nil {
			return
		}
		d.goRun(func() { d.handleAdmin(ctx, c) })
	}
}

func (d *Daemon) handleAdmin(ctx context.Context, c net.Conn) {
	br := bufio.NewReaderSize(io.LimitReader(c, 8<<20), 64<<10)
	line, err := br.Peek(1)
	_ = line
	if err != nil {
		c.Close()
		return
	}
	raw, err := br.ReadBytes('\n')
	if err != nil && len(raw) == 0 {
		c.Close()
		return
	}
	var req adminRequest
	_ = json.Unmarshal(raw, &req)
	switch req.Op {
	case "hook":
		// ServeAdminConn reads its own request line, so hand it the bytes we consumed.
		d.Hook.ServeAdminConn(ctx, &replayConn{Conn: c, r: io.MultiReader(strings.NewReader(string(raw)), c)})
		return
	case "status":
		reply(c, d.status())
	case "ls":
		l := d.list()
		if req.Policies {
			d.listPolicies(ctx, l.Entities)
		}
		reply(c, l)
	case "gc":
		reply(c, d.gcOp(ctx, req.Older, req.DryRun, req.Ignored))
	case "policy":
		if req.Sub != "set" {
			reply(c, d.policyOp(ctx, req.To, nil))
			break
		}
		p, err := req.policy()
		if err == nil && p == (entity.Policy{}) {
			err = errors.New("nothing to set: give --timeout, --idle-stop or --max-turns")
		}
		if err != nil {
			reply(c, PolicyReply{OpError: opErr("bad_request", "%v", err)})
			break
		}
		reply(c, d.policyOp(ctx, req.To, &policyOrder{Set: &p}))
	case "send":
		if req.CallerID != "" {
			reply(c, d.sendAs(ctx, entity.ID(req.CallerID), req.To, req.Text))
		} else {
			reply(c, d.send(ctx, req.To, req.Text))
		}
	case "spawn":
		reply(c, d.spawnLocal(ctx, req))
	case "ssh":
		reply(c, d.sshOp(ctx, req))
	case "join_at":
		reply(c, d.joinAt(ctx, req.Machine, time.Duration(req.TTL)*time.Second))
	case "mesh":
		reply(c, d.meshStatus())
	case "stop":
		reply(c, d.stopOp(ctx, req))
	case "group":
		reply(c, d.groupOp(req.Sub, req.To, req.Addrs))
	case "machines":
		reply(c, d.machines())
	case "resolve":
		reply(c, d.resolveOp(req.To))
	case "whoami":
		reply(c, d.callerOp(ctx, req))
	case "attach":
		reply(c, d.attachOp(req.To))
	case "alias":
		reply(c, d.aliasOp(ctx, req))
	case "resume":
		reply(c, d.resumeOp(ctx, req.To, req.Text))
	case "tail":
		d.tailOp(ctx, c, req.To)
	case "msg":
		reply(c, d.msgOp(ctx, req.ID, req.To, req.N))
	case "result":
		reply(c, d.resultOp(ctx, req.To, req.N, req.After, time.Duration(req.Wait*float64(time.Second))))
	case "wait":
		reply(c, d.waitOp(ctx, req.Addrs, req.Any, time.Duration(req.Wait*float64(time.Second))))
	case "fetch":
		reply(c, d.fetchOp(ctx, req.To, req.Repo, req.Branch))
	case "cp":
		reply(c, d.copyOp(ctx, req.To, req.Path, req.Local, req.Upload))
	case "move":
		reply(c, d.moveOp(ctx, req.To, req.Machine, req.Cwd))
	case "peek":
		reply(c, d.peekOp(ctx, req.To))
	case "spool":
		reply(c, d.spoolOp(req))
	case "metrics":
		reply(c, map[string]string{"text": string(d.MetricsText())})
	case "health":
		reply(c, d.Health())
	case "log-level":
		lvl, err := d.SetLogLevel(req.Level)
		r := map[string]string{"level": lvl}
		if err != nil {
			r["error"] = err.Error()
		}
		reply(c, r)
	case "reload":
		reply(c, d.Reload())
	case "trace":
		reply(c, d.CollectTrace(ctx, req.ID))
	case "top":
		reply(c, d.Top())
	case "pprof":
		// P18-R10: profiles are served here, on the 0600 admin socket, and never over TCP.
		b, err := d.Profile(ctx, req.Profile, req.Seconds)
		r := PprofReply{Data: b}
		if err != nil {
			r.Error = err.Error()
		}
		reply(c, r)
	default:
		reply(c, map[string]string{"error": "unknown op"})
	}
}

// policy reads the flags of a spawn or of `rsap policy set`.
func (q adminRequest) policy() (p entity.Policy, err error) {
	if q.Timeout != "" {
		if err := entity.SetSpan(&p.Timeout, q.Timeout); err != nil {
			return p, fmt.Errorf("--timeout: %w", err)
		}
	}
	if q.IdleStop != "" {
		if err := entity.SetSpan(&p.IdleStop, q.IdleStop); err != nil {
			return p, fmt.Errorf("--idle-stop: %w", err)
		}
	}
	if q.MaxTurns != "" {
		if err := entity.SetTurns(&p.MaxTurns, q.MaxTurns); err != nil {
			return p, fmt.Errorf("--max-turns: %w", err)
		}
	}
	return p, nil
}

// replayConn lets ServeAdminConn re-read a request line that handleAdmin already consumed.
type replayConn struct {
	net.Conn
	r io.Reader
}

func (r *replayConn) Read(p []byte) (int, error) { return r.r.Read(p) }

func reply(c net.Conn, v any) {
	defer c.Close()
	b, _ := json.Marshal(v)
	c.Write(append(b, '\n'))
}

func (d *Daemon) status() Status {
	spawned := 0
	all := d.Registry.Snapshot().All()
	for _, e := range all {
		if e.Label != entity.LabelNone {
			spawned++
		}
	}
	v, _ := claudeVersion(d.cfg.ClaudeBin)()
	certEnds, certErr := d.certStatus()
	h := d.Health()
	lvl, _ := d.SetLogLevel("")
	reachable := ""
	if d.Mesh != nil {
		reachable = d.Mesh.Reachable()
	}
	return Status{
		Reachable:     reachable,
		SchemaVersion: StatusSchemaVersion,
		Alerts:        d.Alerts(v), Health: &h, LogLevel: lvl, MetricsAddr: d.MetricsAddr(),
		CertExpires: certEnds, CertError: certErr,
		Running: true, Machine: d.cfg.Machine, PID: os.Getpid(),
		UptimeSeconds: int64(time.Since(d.started).Seconds()),
		HookURL:       d.HookURL(), Sessions: len(all), Spawned: spawned, Claude: v,
		Inventory: d.Inventory.Current().Line(),
	}
}

func (d *Daemon) list() ListReply {
	var out ListReply
	snap := d.Registry.Snapshot()
	now := func(id entity.ID) string { // of a session that may have moved
		if e, ok := snap.Follow(id); ok {
			return string(e.ID)
		}
		return string(id)
	}
	for _, e := range snap.All() {
		if e.Role == entity.RoleExt || e.MovedTo() != "" {
			continue
		}
		out.Entities = append(out.Entities, Listed{
			ID: string(e.ID), Alias: e.Alias, Role: string(e.Role), Label: string(e.Label),
			Status: string(e.Status), Address: "uds:" + d.Peers.SocketFor(*e),
			Parent: now(e.Parent), Root: now(e.TreeRoot()), Depth: e.TreeDepth(), With: e.With(),
		})
	}
	return out
}

// shellNote ends every message of `rsap send`. A shell has no session: nothing listens at the address the message comes
// from, and a session that answers there gets an error and reports that instead of its answer.
const shellNote = "\n\n(Sent from a shell with `rsap send`, which reads what you answer as text. Neither SendMessage nor session_send or send_message can reach it.)"

// send delivers a message from the operator (an ext sender) to addr, an entity ID, an
// alias, "@alias", "uds:<peer path>" or a peer socket path.
func (d *Daemon) send(ctx context.Context, addr, text string) SendReply {
	dest, ok := d.resolve(addr)
	if !ok {
		return SendReply{Result: "unknown_destination", Error: fmt.Sprintf("no session matches %q (see `rsap ls`)", addr)}
	}
	from := "uds:" + filepath.Join(d.cfg.Home, "cli.sock")
	return d.deliverLine(ctx, dest, messageLine("", from, "rsap", text+shellNote), router.Envelope{})
}

// sendAs delivers a message of a session of this machine that is known by other means than its socket.
func (d *Daemon) sendAs(ctx context.Context, from entity.ID, addr, text string) SendReply {
	dest, ok := d.resolve(addr)
	if !ok {
		return SendReply{Result: "unknown_destination", Error: fmt.Sprintf("no session matches %q (see mesh_sessions)", addr)}
	}
	e, ok := d.Registry.Get(from)
	if !ok || e.Machine != d.cfg.Machine {
		return SendReply{Result: "caller_unknown", Error: fmt.Sprintf("no session %s on this machine", from)}
	}
	// The router names the sender itself; what the line says does not count.
	line := messageLine("", "uds:"+d.Peers.SocketFor(*e), firstNonEmpty(e.Alias, string(e.ID)), text)
	return d.deliverLine(ctx, dest, line, router.Envelope{Local: from})
}

func (d *Daemon) deliverLine(ctx context.Context, dest string, body []byte, env router.Envelope) SendReply {
	t0 := time.Now()
	res := d.Router.HandleEnv(ctx, dest, body, env)
	d.observeLine(t0, dest, body, res)
	var r struct {
		Result string `json:"result"`
		MsgID  string `json:"msg_id"`
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(res, &r)
	if code, why, yes := d.refused(dest, r.Result); yes {
		r.Result, r.Detail = code, why
	}
	return SendReply{Result: r.Result, MsgID: r.MsgID, Detail: r.Detail}
}

func escapeAttr(s string) string {
	return strings.ReplaceAll(escapeBody(strings.Join(strings.Fields(s), " ")), `"`, "&quot;")
}

func escapeBody(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// resolve maps an address in any accepted form to the router's destination name
// (PRD-03 P03-R7).
func (d *Daemon) resolve(addr string) (string, bool) {
	addr = strings.TrimPrefix(addr, "uds:")
	if strings.HasPrefix(addr, "/") { // a peer socket path
		b := strings.TrimSuffix(filepath.Base(addr), ".sock")
		if strings.HasPrefix(b, "@") {
			addr = b
		} else if i := strings.LastIndex(b, "-"); i > 0 {
			addr = b[:i] + "/" + b[i+1:]
		}
	}
	addr = strings.TrimPrefix(addr, "[REMOTE]")
	addr = strings.TrimPrefix(addr, "[LOCAL]")
	if addr == "@all" || strings.HasPrefix(addr, "@machine:") {
		return addr, true
	}
	if g, ok := groupOf(addr); ok {
		_, ok = d.Registry.Snapshot().Group(g)
		return groupPrefix + g, ok
	}
	if e, ok := d.Registry.Snapshot().Follow(entity.ID(addr)); ok && registry.GroupName(e) == "" {
		return string(e.ID), true
	}
	if e, ok := d.Registry.ByAlias(strings.TrimPrefix(addr, "@")); ok {
		return string(e.ID), true
	}
	return "", false
}

// PprofReply answers the "pprof" op: Data is the profile in pprof's protobuf format.
type PprofReply struct {
	Data  []byte `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

// SpawnReply answers the "spawn" op (`rsap spawn local`). Code is a stable error code
// (spawn.Code strings plus "bad_alias" and "bad_machine") when OK is false.
type SpawnReply struct {
	OK           bool   `json:"ok"`
	Code         string `json:"code,omitempty"`
	Error        string `json:"error,omitempty"`
	Alias        string `json:"alias,omitempty"`
	ID           string `json:"id,omitempty"`
	Label        string `json:"label,omitempty"`
	Machine      string `json:"machine,omitempty"`
	Model        string `json:"model,omitempty"` // read back from the transcript; "" while pending
	Agent        string `json:"agent,omitempty"`
	With         string `json:"with,omitempty"` // the coding agent, when it is not Claude Code
	Mode         string `json:"mode,omitempty"`
	Status       string `json:"status,omitempty"`
	Address      string `json:"address,omitempty"`       // "uds:<peer socket>"
	AliasAddress string `json:"alias_address,omitempty"` // "@alias"
	FirstReply   string `json:"first_reply,omitempty"`
	Note         string `json:"note,omitempty"`
	Placement    string `json:"placement,omitempty"` // Remote: why this machine
	Cwd          string `json:"cwd,omitempty"`       // with --worktree: the worktree
	Branch       string `json:"branch,omitempty"`    // with --worktree: its branch
	Copy         bool   `json:"copy,omitempty"`      // cwd is a copy of the repository given with --repo

	Group        string       `json:"group,omitempty"`
	GroupAddress string       `json:"group_address,omitempty"`
	Item         string       `json:"item,omitempty"`
	Sessions     []SpawnReply `json:"sessions,omitempty"` // a fan-out: one for each session, with its own code when it did not start
}

const maxAdminWait = 10 * time.Minute

// spawnLocal starts a LocalClaudeSession on this machine through the same adapter the
// PreToolUse hook uses (PRD-16 P16-R1, PRD-12). Local sessions always run here (D16).
func (d *Daemon) spawnLocal(ctx context.Context, req adminRequest) SpawnReply {
	fail := func(code, format string, a ...any) SpawnReply {
		return SpawnReply{Code: code, Error: fmt.Sprintf(format, a...)}
	}
	if req.Machine != "" && !req.Remote {
		return fail("bad_machine", "a Local session always runs on this machine (%s); --machine is only for Remote sessions (D16)", d.cfg.Machine)
	}
	alias := entity.StripLabel(req.Alias)
	if alias != "" {
		if err := entity.ValidAlias(alias); err != nil {
			return fail("bad_alias", "%q cannot be an alias: use 1-32 lowercase letters, digits, '-' or '_', starting with a letter or digit, and not rsap or all", req.Alias)
		}
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return fail(string(spawn.CodeBadRequest), "prompt is empty")
	}
	if req.Cwd != "" {
		if st, err := os.Stat(req.Cwd); err != nil || !st.IsDir() {
			return fail(string(spawn.CodeBadRequest), "cwd %q is not a directory", req.Cwd)
		}
	}
	wait := time.Duration(req.Wait * float64(time.Second))
	if wait < 0 {
		wait = 0
	}
	if wait > maxAdminWait {
		wait = maxAdminWait
	}
	if req.Notify != "" && !hook.ValidNotify(req.Notify) {
		return fail(string(spawn.CodeBadRequest), "--notify %q is not auto, every or off", req.Notify)
	}
	if req.Worktree != "" && req.Cwd == "" {
		return fail(string(spawn.CodeBadRequest), "--worktree needs --cwd, a Git repository on the machine of the session")
	}
	if req.Repo != "" && (req.Cwd != "" || req.Worktree != "" || !filepath.IsAbs(req.Repo) && req.CallerID == "") {
		return fail(string(spawn.CodeBadRequest), "--repo is an absolute path and cannot go with --cwd or --worktree: it gives the session a directory of its own")
	}
	policy, err := req.policy()
	if err != nil {
		return fail(string(spawn.CodeBadRequest), "%v", err)
	}
	mode := req.Mode
	if req.With == agent.Claude {
		req.With = ""
	}
	if mode == "" && req.With == "" {
		mode = "auto"
	}
	kind, machine := hook.KindLocal, ""
	if req.Remote {
		kind, machine = hook.KindRemote, req.Machine
		if machine == "" {
			machine = "auto"
		}
	}
	var parent entity.ID
	if strings.HasPrefix(req.CallerSession, keyPrefix) { // the shell of a session of another agent
		r := d.callerOp(ctx, req)
		if r.Code != "" {
			return fail(r.Code, "%s. A session starts others with the tool session_spawn", r.Error)
		}
		parent = entity.ID(r.ID)
	} else if req.CallerSession != "" {
		if e, ok := d.sessionByClaudeID(req.CallerSession); ok {
			parent = e.ID
		}
	}
	callerCwd := ""
	if req.CallerID != "" {
		e, ok := d.Registry.Get(entity.ID(req.CallerID))
		if !ok {
			return fail("caller_unknown", "no session %s", req.CallerID)
		}
		parent, callerCwd = e.ID, e.Cwd
		if req.Repo != "" && !filepath.IsAbs(req.Repo) {
			req.Repo = filepath.Join(e.Cwd, req.Repo)
		}
		req.Prompt += hook.Note(firstNonEmpty(e.Alias, string(e.ID)), req.Notify != hook.NotifyOff, req.With)
	}
	if f := req.Fan.EachFile; f != "" && !filepath.IsAbs(f) {
		if callerCwd == "" {
			return fail(string(spawn.CodeBadRequest), "--each-file %s is not an absolute path", f)
		}
		req.Fan.EachFile = filepath.Join(callerCwd, f)
	}
	order := hook.SpawnRequest{
		Fan:  req.Fan,
		With: req.With, CallerCwd: callerCwd,
		Parent: parent, AllowSpawn: req.AllowSpawn, Notify: req.Notify, Worktree: req.Worktree, Repo: req.Repo, Untracked: req.RepoUntracked,
		Kind: kind, Machine: machine, Alias: alias, AliasGiven: alias != "",
		Model: req.Model, Mode: mode, Agent: req.Agent, Cwd: req.Cwd,
		Task: req.Prompt, Wait: wait, AgentSock: req.AgentSock, FromCLI: req.CallerID == "",
		MinRAM: parseSize(req.MinRAM), MinDisk: parseSize(req.MinDisk), Tags: req.Tags, Exclude: req.Exclude,
		Policy: policy,
	}
	var res hook.SpawnResult
	if req.Fan.Many() {
		var all hook.FanResult
		if all, err = d.fanOut(ctx, order); err == nil {
			return fanReply(all, mode)
		}
	} else {
		res, err = spawnerAdapter{d}.Spawn(ctx, order)
	}
	if err != nil {
		code := string(spawn.CodeOf(err))
		var ce interface{ ErrorCode() string }
		if errors.As(err, &ce) {
			code = ce.ErrorCode()
		}
		if code == "" {
			code = string(spawn.CodeSpawnFailed)
		}
		return SpawnReply{Code: code, Error: err.Error()}
	}
	return spawnReply(res, mode)
}

// StopReply answers the "stop" op. Result is "stopped", "already_stopped" or, for a dry
// run, "would_stop". Code is "not_found", "foreground_session", "not_stoppable" or a
// spawn.Code when Result is empty.
type StopReply struct {
	Result string      `json:"result,omitempty"`
	Code   string      `json:"code,omitempty"`
	Error  string      `json:"error,omitempty"`
	ID     string      `json:"id,omitempty"`
	Alias  string      `json:"alias,omitempty"`
	Role   string      `json:"role,omitempty"`
	Label  string      `json:"label,omitempty"`
	Status string      `json:"status,omitempty"`
	Group  string      `json:"group,omitempty"`
	Tree   []StopReply `json:"tree,omitempty"` // stop --tree and of a group: every session, in the order they were stopped
}

// stop resolves addr like `send` does and stops a background session. Foreground sessions
// are the operator's own terminals and are never stopped (PRD-16 P16-R10, PRD-11).
func (d *Daemon) stop(ctx context.Context, addr string, dry bool) StopReply {
	dest, ok := d.resolve(addr)
	var e *entity.Entity
	if ok {
		e, ok = d.Registry.Get(entity.ID(dest))
	}
	if !ok || e == nil {
		return StopReply{Code: "not_found", Error: fmt.Sprintf("no session matches %q (see `rsap ls`)", addr)}
	}
	r := StopReply{ID: string(e.ID), Alias: e.Alias, Role: string(e.Role), Label: string(e.Label), Status: string(e.Status)}
	switch e.Role {
	case entity.RoleFG:
		r.Code = "foreground_session"
		r.Error = fmt.Sprintf("%s is a foreground (interactive) session: it is someone's terminal, so rsap will not stop it. Exit it from its own terminal", e.ID)
		return r
	case entity.RoleBG:
	default:
		r.Code = "not_stoppable"
		r.Error = fmt.Sprintf("%s is not a background session", e.ID)
		return r
	}
	if e.Status == entity.StatusStopped {
		r.Result = "already_stopped"
		return r
	}
	if dry {
		r.Result = "would_stop"
		return r
	}
	if e.Machine != "" && e.Machine != d.cfg.Machine {
		// The session is owned by another machine: ask that machine to stop it. This machine's
		// spawner knows nothing about it.
		if d.RPCClient == nil || d.Mesh == nil {
			r.Code, r.Error = "not_in_mesh", fmt.Sprintf("%s lives on %s but this machine is not in a mesh", e.ID, e.Machine)
			return r
		}
		if err := d.RPCClient.Stop(ctx, e.Machine, meshproto.StopRequest{ID: e.ID}); err != nil {
			r.Code, r.Error = "remote_stop_failed", err.Error()
			var ce interface{ ErrorCode() string }
			if errors.As(err, &ce) && ce.ErrorCode() != "" {
				r.Code = ce.ErrorCode()
			}
			return r
		}
		// the owner's next registry announcement carries the new status; show it at once
		_ = d.Registry.SetStatus(e.ID, entity.StatusStopped)
		r.Result, r.Status = "stopped", string(entity.StatusStopped)
		return r
	}
	if err := d.Spawner.Stop(ctx, e.ID); err != nil {
		r.Code, r.Error = string(spawn.CodeOf(err)), err.Error()
		if r.Code == "" {
			r.Code = string(spawn.CodeSpawnFailed)
		}
		return r
	}
	_ = d.Registry.SetStatus(e.ID, entity.StatusStopped)
	r.Result, r.Status = "stopped", string(entity.StatusStopped)
	return r
}
