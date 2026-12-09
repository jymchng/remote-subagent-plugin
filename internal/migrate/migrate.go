package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/daemon"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
)

// Exit codes, the same numbers as internal/cli.
const (
	ExitGeneric  = 1
	ExitUsage    = 2
	ExitNotFound = 6
	ExitAuth     = 7 // confirmation required
)

// Error carries the exit code the CLI should return.
type Error struct {
	Code int
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

func fail(code int, format string, a ...any) error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, a...)}
}

// Names of the v1 (Python) files and of the Go files, relative to Home.
const (
	BackupDir     = "backup-v1"
	RecordFile    = "migration.json"
	manifestFile  = "MANIFEST.json"
	defaultListen = "0.0.0.0:7777"
)

// v1Entries are the v1 files and directories that are backed up when present. Runtime state
// (sockets, pid files, logs, peers/) is deliberately not backed up: the Python daemons
// recreate it.
var v1Entries = []string{
	"local.json", "remote.json", "certs", "remote.crt", "remote.key",
	"sessions.json", "claude-settings.json", "plugin",
}

// goPaths are the paths the Go side owns. A migration creates only some of them (pki/,
// mesh.json, migration.json); the rest are listed because the daemon creates them and an
// existing one means Go state is already here.
var goPaths = []string{"pki", "mesh.json", "spool", "dedup", RecordFile, BackupDir}

// Options configures a run. Zero values for the function fields select the real thing.
type Options struct {
	Home     string // RSAP_HOME
	Machine  string // this machine's mesh name (founder or member)
	Listen   string // host:port the founder accepts mesh links on (default 0.0.0.0:7777)
	DryRun   bool
	Rollback bool
	Out      io.Writer

	// Confirm is called after the plan is printed and before anything changes. Nil means yes.
	Confirm func() error
	// LookPath finds the claude binary (default exec.LookPath).
	LookPath func(file string) (string, error)
	// Claude runs `<bin> agents --json --all` and returns its output (default: exec with an
	// argument vector and a 60 second timeout).
	Claude func(ctx context.Context, bin string) ([]byte, error)
	// DaemonRunning reports whether a Go daemon answers on Home's admin socket.
	DaemonRunning func(home string) bool
	Now           func() time.Time
}

func (o *Options) defaults() {
	if o.Out == nil {
		o.Out = io.Discard
	}
	if o.Listen == "" {
		o.Listen = defaultListen
	}
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.Claude == nil {
		o.Claude = func(ctx context.Context, bin string) ([]byte, error) {
			ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			return exec.CommandContext(ctx, bin, "agents", "--json", "--all").Output()
		}
	}
	if o.DaemonRunning == nil {
		o.DaemonRunning = adminAnswers
	}
	if o.Now == nil {
		o.Now = time.Now
	}
}

// adminAnswers reports whether something accepts connections on Home/rsapd.sock.
func adminAnswers(home string) bool {
	c, err := net.DialTimeout("unix", filepath.Join(home, "rsapd.sock"), 2*time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// v1 config as written by rsap/config.py (only the fields migration needs; secrets are read
// to validate the file and never copied into the Go state).
type v1Remote struct {
	Host       string `json:"host"`
	Port       int    `json:"port"`
	ServerName string `json:"server_name"`
	Token      string `json:"token"`
	CAFile     string `json:"cafile"`
}

type v1Local struct {
	Remotes map[string]v1Remote `json:"remotes"`
}

type v1RemoteCfg struct {
	ListenHost string `json:"listen_host"`
	ListenPort int    `json:"listen_port"`
	Root       string `json:"root"`
	Model      string `json:"model"`
	ClaudeBin  string `json:"claude_bin"`
}

// Record is Home/migration.json: what a migration did, so it can be undone.
type Record struct {
	Version     int          `json:"version"`
	State       string       `json:"state"` // "migrated"
	CreatedAt   string       `json:"created_at"`
	Machine     string       `json:"machine"`
	Role        string       `json:"role"` // "founder" or "member"
	V1Roles     []string     `json:"v1_roles"`
	Backup      string       `json:"backup"`
	Created     []Created    `json:"created"` // files migrate wrote (not migration.json itself)
	CreatedDirs []string     `json:"created_dirs,omitempty"`
	V1Remotes   []RemoteInfo `json:"v1_remotes,omitempty"`
	V1Server    *ServerInfo  `json:"v1_server,omitempty"`
	Next        []string     `json:"next"`
}

// Created is one file migrate created and its SHA-256 at that moment.
type Created struct {
	Path   string `json:"path"` // relative to Home
	SHA256 string `json:"sha256"`
}

// RemoteInfo describes an old v1 remote (no secrets).
type RemoteInfo struct {
	Name string `json:"name"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

// ServerInfo describes a v1 machine B's settings (no secrets).
type ServerInfo struct {
	ListenHost string `json:"listen_host,omitempty"`
	ListenPort int    `json:"listen_port,omitempty"`
	Root       string `json:"root,omitempty"`
	Model      string `json:"model,omitempty"`
}

// found is what detection learned about the v1 install.
type found struct {
	local     *v1Local
	remote    *v1RemoteCfg
	entries   []string // v1Entries present
	remoteBin string
}

func (f *found) roles() []string {
	var r []string
	if f.local != nil {
		r = append(r, "local (machine A)")
	}
	if f.remote != nil {
		r = append(r, "remote (machine B)")
	}
	return r
}

func (f *found) roleKeys() []string {
	var r []string
	if f.local != nil {
		r = append(r, "local")
	}
	if f.remote != nil {
		r = append(r, "remote")
	}
	return r
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// detect reads and validates the v1 files. A file that does not parse is an error and nothing
// has been touched.
func detect(home string) (*found, error) {
	f := &found{}
	if b, err := os.ReadFile(filepath.Join(home, "local.json")); err == nil {
		var l v1Local
		if err := decodeObject(b, &l); err != nil {
			return nil, fail(ExitGeneric, "%s is not valid v1 configuration (%v); nothing was changed. Fix or move it and run again", filepath.Join(home, "local.json"), err)
		}
		f.local = &l
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fail(ExitGeneric, "cannot read local.json: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(home, "remote.json")); err == nil {
		var r v1RemoteCfg
		if err := decodeObject(b, &r); err != nil {
			return nil, fail(ExitGeneric, "%s is not valid v1 configuration (%v); nothing was changed. Fix or move it and run again", filepath.Join(home, "remote.json"), err)
		}
		f.remote = &r
		f.remoteBin = r.ClaudeBin
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fail(ExitGeneric, "cannot read remote.json: %v", err)
	}
	if f.local == nil && f.remote == nil {
		return f, nil
	}
	for _, e := range v1Entries {
		if exists(filepath.Join(home, e)) {
			f.entries = append(f.entries, e)
		}
	}
	return f, nil
}

// decodeObject decodes b into v and insists the top level is a JSON object.
func decodeObject(b []byte, v any) error {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(b, &probe); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// SanitizeMachine turns a v1 remote name into a valid mesh machine name.
func SanitizeMachine(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 32 {
		out = strings.Trim(out[:32], "-")
	}
	if !entity.ValidMachine(out) {
		return "machine"
	}
	return out
}

// Run executes the migration (or its rollback). It never starts or stops a daemon or session.
func Run(ctx context.Context, o Options) error {
	o.defaults()
	if o.Home == "" {
		return fail(ExitUsage, "no RSAP_HOME")
	}
	if o.Rollback {
		return rollback(ctx, &o)
	}
	return migrate(ctx, &o)
}

func migrate(ctx context.Context, o *Options) error {
	out := o.Out
	home := o.Home

	// Already migrated: the record is the marker. Say so and do nothing.
	if rec, err := readRecord(home); err == nil && rec.State == "migrated" {
		fmt.Fprintf(out, "already migrated (%s, role %s, machine %q). Nothing to do.\n", filepath.Join(home, RecordFile), rec.Role, rec.Machine)
		for _, n := range rec.Next {
			fmt.Fprintln(out, "  "+n)
		}
		fmt.Fprintln(out, "To undo: rsap migrate --rollback")
		return nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fail(ExitGeneric, "cannot read %s: %v", filepath.Join(home, RecordFile), err)
	}

	f, err := detect(home)
	if err != nil {
		return err
	}
	if f.local == nil && f.remote == nil {
		fmt.Fprintf(out, "no v1 (Python) RSAP install found in %s (no local.json or remote.json). Nothing to migrate.\n", home)
		return nil
	}
	fmt.Fprintf(out, "found a v1 install in %s, role(s): %s\n", home, strings.Join(f.roles(), " and "))

	if o.Machine == "" || !entity.ValidMachine(o.Machine) {
		return fail(ExitUsage, "machine name %q is not valid (lowercase letters, digits and '-', at most 32); pass --name", o.Machine)
	}

	// Refusals before anything is written.
	if bad := nonEmptyDir(filepath.Join(home, BackupDir)); bad {
		return fail(ExitGeneric, "%s already exists and is not empty; refusing to overwrite a backup. Move it away, or run `rsap migrate --rollback` to restore from it", filepath.Join(home, BackupDir))
	}
	var collisions []string
	for _, p := range goPaths {
		if p == BackupDir || p == RecordFile {
			continue
		}
		if exists(filepath.Join(home, p)) {
			collisions = append(collisions, p)
		}
	}
	if len(collisions) > 0 {
		return fail(ExitGeneric, "these Go paths already exist in %s: %s. v1 does not use them, so this is Go state (or something else) that migration must not overwrite. Move or remove them and run again", home, strings.Join(collisions, ", "))
	}

	founder := f.local != nil
	role := "member"
	if founder {
		role = "founder"
	}

	// --- the plan ---
	fmt.Fprintln(out, "\nplan:")
	fmt.Fprintf(out, "  1. back up to %s (originals are never deleted):\n", filepath.Join(home, BackupDir))
	for _, e := range f.entries {
		fmt.Fprintf(out, "       %s\n", filepath.Join(home, e))
	}
	fmt.Fprintf(out, "       + %s (hashes of the backed-up files)\n", filepath.Join(BackupDir, manifestFile))
	step := 2
	if founder {
		fmt.Fprintf(out, "  %d. create the mesh CA and this machine's identity as %q: %s/{ca.key,ca.crt,machine.key,machine.crt,mesh.json}\n", step, o.Machine, filepath.Join(home, "pki"))
		step++
		fmt.Fprintf(out, "  %d. write %s (listen %s)\n", step, filepath.Join(home, "mesh.json"), o.Listen)
		step++
	}
	fmt.Fprintf(out, "  %d. write %s (what was created, with SHA-256, for --rollback)\n", step, filepath.Join(home, RecordFile))
	step++
	fmt.Fprintf(out, "  %d. run: nothing is started or stopped. ~/.claude.json is not touched.\n", step)
	if f.remote != nil {
		fmt.Fprintf(out, "     read-only: `claude agents --json --all` to list v1 [REMOTE] sessions, if claude is on PATH\n")
	}

	// --- sessions (read only; also in dry-run) ---
	if f.remote != nil {
		reportSessions(ctx, o, f)
	}

	// --- next steps (computed now so dry-run shows them) ---
	var next []string
	var v1rem []RemoteInfo
	if founder {
		names := make([]string, 0, len(f.local.Remotes))
		for n := range f.local.Remotes {
			names = append(names, n)
		}
		sort.Strings(names)
		next = append(next, fmt.Sprintf("rsap up   # start the Go daemon on this machine (the founder) first; joins are answered by it"))
		for _, n := range names {
			r := f.local.Remotes[n]
			v1rem = append(v1rem, RemoteInfo{Name: n, Host: r.Host, Port: r.Port})
			mn := SanitizeMachine(n)
			next = append(next,
				fmt.Sprintf("rsap mesh token --host <ADDRESS-OF-THIS-MACHINE> --ttl 1h   # for old remote %q (v1: %s:%d); prints a token", n, r.Host, r.Port),
				fmt.Sprintf("    then ON %s run: rsap mesh join <that token> --name %s", n, mn))
		}
		if len(names) == 0 {
			next = append(next, "local.json lists no remotes, so there is nobody to invite yet: `rsap mesh token --host <ADDRESS-OF-THIS-MACHINE>` makes a token when you have one")
		}
	} else {
		next = append(next, fmt.Sprintf("get a token from the founder machine (the one that had local.json): on it run `rsap mesh token --host <ITS-ADDRESS>`, then on THIS machine:"),
			fmt.Sprintf("rsap mesh join <token> --name %s", o.Machine),
			"rsap up")
	}
	var srv *ServerInfo
	if f.remote != nil {
		srv = &ServerInfo{ListenHost: f.remote.ListenHost, ListenPort: f.remote.ListenPort, Root: f.remote.Root, Model: f.remote.Model}
	}

	if o.DryRun {
		fmt.Fprintln(out, "\nnext steps after a real run:")
		printNext(out, next, founder, f)
		fmt.Fprintln(out, "\ndry run: nothing was changed.")
		return nil
	}
	if o.Confirm != nil {
		if err := o.Confirm(); err != nil {
			return err
		}
	}

	// --- apply ---
	var cleanup []func()
	undo := func() {
		for i := len(cleanup) - 1; i >= 0; i-- {
			cleanup[i]()
		}
	}
	backupPath := filepath.Join(home, BackupDir)
	if err := makeBackup(home, f.entries); err != nil {
		return fail(ExitGeneric, "backup failed, nothing else was written: %v", err)
	}
	cleanup = append(cleanup, func() { os.RemoveAll(backupPath) })

	rec := Record{
		Version: 1, State: "migrated", CreatedAt: o.Now().UTC().Format(time.RFC3339),
		Machine: o.Machine, Role: role, V1Roles: f.roleKeys(), Backup: BackupDir,
		V1Remotes: v1rem, V1Server: srv, Next: next,
	}
	if founder {
		if _, err := pki.Init(home, o.Machine, o.Now()); err != nil {
			undo()
			return fail(ExitGeneric, "creating the mesh failed (the backup was removed again; v1 files untouched): %v", err)
		}
		pkiDir := filepath.Join(home, "pki")
		cleanup = append(cleanup, func() { os.RemoveAll(pkiDir) })
		rec.CreatedDirs = append(rec.CreatedDirs, "pki")
		ents, err := os.ReadDir(pkiDir)
		if err != nil {
			undo()
			return fail(ExitGeneric, "%v", err)
		}
		for _, e := range ents {
			if e.IsDir() {
				continue
			}
			h, err := fileSHA(filepath.Join(pkiDir, e.Name()))
			if err != nil {
				undo()
				return fail(ExitGeneric, "%v", err)
			}
			rec.Created = append(rec.Created, Created{Path: filepath.Join("pki", e.Name()), SHA256: h})
		}
		mp := filepath.Join(home, "mesh.json")
		if err := daemon.SaveMeshConfig(mp, daemon.MeshConfig{Listen: o.Listen}); err != nil {
			undo()
			return fail(ExitGeneric, "writing mesh.json: %v", err)
		}
		cleanup = append(cleanup, func() { os.Remove(mp) })
		h, err := fileSHA(mp)
		if err != nil {
			undo()
			return fail(ExitGeneric, "%v", err)
		}
		rec.Created = append(rec.Created, Created{Path: "mesh.json", SHA256: h})
	}
	if err := writeRecord(home, rec); err != nil {
		undo()
		return fail(ExitGeneric, "writing %s: %v", RecordFile, err)
	}

	fmt.Fprintf(out, "\nmigrated. v1 files are untouched and backed up in %s.\n", backupPath)
	fmt.Fprintln(out, "\nnext steps:")
	printNext(out, next, founder, f)
	fmt.Fprintln(out, "\nTo undo: rsap migrate --rollback (stop the Go daemon first with `rsap down`).")
	return nil
}

func printNext(out io.Writer, next []string, founder bool, f *found) {
	if founder {
		fmt.Fprintln(out, "This machine had local.json (machine A), so it becomes the FOUNDER of the new mesh: it holds the")
		fmt.Fprintln(out, "mesh CA and is the one that can mint join tokens. In v1 machine A dialled each remote with a")
		fmt.Fprintln(out, "shared token and a pinned certificate; those secrets do not carry over. Each old remote joins")
		fmt.Fprintln(out, "instead with a one-time token from this machine, and must be able to reach this machine's mesh")
		fmt.Fprintln(out, "join port (listen port + 1).")
		if f.remote != nil {
			fmt.Fprintln(out, "It also had remote.json, so its own [REMOTE] sessions need no join: the founder daemon adopts them.")
		}
	} else {
		fmt.Fprintln(out, "This machine had remote.json (machine B, it hosts sessions). A machine cannot create or join a mesh")
		fmt.Fprintln(out, "on its own: it needs a one-time token from a founder, so migration cannot finish the join for you.")
		fmt.Fprintln(out, "The founder is the machine that had local.json (machine A).")
	}
	for _, n := range next {
		fmt.Fprintln(out, "  "+n)
	}
}

// reportSessions lists v1 [REMOTE] sessions through claude, only when claude is available.
// Nothing here can fail the migration.
func reportSessions(ctx context.Context, o *Options, f *found) {
	out := o.Out
	bin := f.remoteBin
	if bin == "" {
		bin = "claude"
	}
	path, err := o.LookPath(bin)
	if err != nil {
		fmt.Fprintf(out, "\nsessions: %q is not on PATH, so v1 [REMOTE] sessions were not listed. They are not touched either way,\nand the Go daemon adopts any `[REMOTE] ...` session it finds by name.\n", bin)
		return
	}
	raw, err := o.Claude(ctx, path)
	if err != nil {
		fmt.Fprintf(out, "\nsessions: `claude agents --json --all` failed (%v); sessions were not listed. They are not touched.\n", err)
		return
	}
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		fmt.Fprintf(out, "\nsessions: could not read the output of `claude agents --json --all` (%v). Sessions are not touched.\n", err)
		return
	}
	n := 0
	for _, r := range rows {
		name, _ := r["name"].(string)
		if !strings.HasPrefix(name, "[REMOTE]") {
			continue
		}
		if n == 0 {
			fmt.Fprintln(out, "\nv1 sessions on this machine (they are NOT stopped or renamed; the Go daemon adopts them by name):")
		}
		n++
		id, _ := r["id"].(string)
		status, _ := r["status"].(string)
		state, _ := r["state"].(string)
		fmt.Fprintf(out, "  %-10s %-8s %-8s %s\n", id, status, state, name)
	}
	if n == 0 {
		fmt.Fprintln(out, "\nsessions: no [REMOTE] sessions are listed by `claude agents --json --all`.")
	}
}

func readRecord(home string) (*Record, error) {
	b, err := os.ReadFile(filepath.Join(home, RecordFile))
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func writeRecord(home string, r Record) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(home, RecordFile), append(b, '\n'), 0o600)
}
