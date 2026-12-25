package daemon

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/guest"
	"github.com/jymchng/remote-subagent-plugin/internal/mesh"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/sshconn"
	"github.com/jymchng/remote-subagent-plugin/internal/sshhost"
	"github.com/jymchng/remote-subagent-plugin/internal/wheel"
)

// The sponsor's side of SSH guests (PRD-35): this daemon starts a guest on a registered host when a session is to
// run there, keeps the link to it, and speaks for it in the mesh (mesh/guest.go).

type guests struct {
	d     *Daemon
	table *sshhost.Table

	mu    sync.Mutex
	hosts map[string]*hostState
}

// hostState is what this process knows about one host.
type hostState struct {
	start sync.Mutex // one bootstrap at a time

	mu       sync.Mutex
	attached bool // a guest was started, and its link is kept up
	base     string
	sha      string
	sock     string // the last SSH_AUTH_SOCK a caller passed, for reconnects; in memory only (P35-R13)
	err      error  // of the last attempt
	used     time.Time
}

func newGuests(d *Daemon) *guests {
	t, err := sshhost.Open(d.cfg.HostsFile())
	if err != nil {
		d.log.Error("SSH hosts not loaded", "err", err)
	}
	return &guests{d: d, table: t, hosts: map[string]*hostState{}}
}

func (g *guests) state(name string) *hostState {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.hosts[name]
	if s == nil {
		s = &hostState{used: time.Now()}
		g.hosts[name] = s
	}
	return s
}

// names are the hosts the other members may ask for. An ad hoc host is known to the machine that named it.
func (g *guests) names() []string {
	var out []string
	for _, h := range g.table.All() {
		if !h.AdHoc {
			out = append(out, h.Name)
		}
	}
	return out
}

// ensureFor serves a request that came from another member.
func (g *guests) ensureFor(ctx context.Context, name string) error {
	_, err := g.ensure(ctx, name, "", false)
	return err
}

func (g *guests) client(h sshhost.Host, sock string) sshhost.Client {
	h.Identity = expandHome(h.Identity)
	return sshhost.Client{Host: h, MeshShort: sshhost.MeshShort(g.d.Identity.MeshID), AgentSock: sock}
}

// ensure makes sure that the host's guest runs and is linked. how says what had to be done, "" if nothing.
func (g *guests) ensure(ctx context.Context, name, sock string, takeover bool) (how string, err error) {
	st := g.state(name)
	st.start.Lock()
	defer st.start.Unlock()
	return g.ensureLocked(ctx, name, sock, takeover)
}

// ensureLocked is ensure for a caller that holds the host's start lock. The host is looked up under the lock: who
// waited for a removal or a promotion must not start a guest there again.
func (g *guests) ensureLocked(ctx context.Context, name, sock string, takeover bool) (how string, err error) {
	h, ok := g.table.Get(name)
	if !ok {
		return "", sshhost.Errorf(sshhost.CodeUnknown, "%q is not a registered SSH host (see `rsap ssh ls`)", name)
	}
	st := g.state(name)
	st.mu.Lock()
	st.used = time.Now()
	if sock != "" {
		st.sock = sock
	}
	sock = st.sock
	st.mu.Unlock()
	if g.d.Mesh.Linked(name) {
		return "", nil
	}
	t0 := time.Now()
	// The caller may stop waiting; the guest it asked for is still wanted.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sshhost.BootstrapTimeout)
	defer cancel()
	stop := context.AfterFunc(g.d.ctx, cancel)
	defer stop()
	how, err = g.bootstrap(ctx, h, st, sock, takeover)
	st.mu.Lock()
	st.err = err
	st.mu.Unlock()
	if err != nil {
		g.d.log.Warn("SSH guest not started", "host", name, "err", err)
		g.audit(audit.OpGuestStart, name, "", err)
		return "", err
	}
	took := time.Since(t0)
	g.d.log.Info("SSH guest attached", "host", name, "how", how, "ms", took.Milliseconds())
	return fmt.Sprintf("%s, %.1f s", how, took.Seconds()), nil
}

func (g *guests) audit(op, name, detail string, err error) {
	ev := audit.Event{Op: op, Target: name, Detail: detail}
	if err != nil {
		ev.Result, ev.Code = audit.ResultError, codeOf(err)
	}
	_ = AuditFor(g.d.cfg.Home, g.d.cfg.Machine).Record(ev)
}

func codeOf(err error) string {
	var ce interface{ ErrorCode() string }
	if errors.As(err, &ce) {
		return ce.ErrorCode()
	}
	return "error"
}

func (g *guests) bootstrap(ctx context.Context, h sshhost.Host, st *hostState, sock string, takeover bool) (string, error) {
	d := g.d
	if d.Mesh.IsMember(h.Name) {
		return "", sshhost.Errorf(sshhost.CodeBadRequest, "%s is also the name of a machine of the mesh: register the host under another one", h.Name)
	}
	c := g.client(h, sock)
	// The binary depends on the platform, which the first probe tells; most hosts have this machine's.
	bin, sha, err := g.binary(ctx, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return "", err
	}
	s, err := c.Open(ctx, sha)
	if err != nil {
		return "", err
	}
	defer func() { s.Close() }()
	if err := s.Check(); err != nil {
		return "", err
	}
	if s.Probe.OS != runtime.GOOS || s.Probe.Arch != runtime.GOARCH {
		if bin, sha, err = g.binary(ctx, s.Probe.OS, s.Probe.Arch); err != nil {
			return "", err
		}
		s.Close()
		if s, err = c.Open(ctx, sha); err != nil {
			return "", err
		}
	}
	p := s.Probe
	sent := !p.Have
	if sent {
		if err := s.Upload(ctx, bin); err != nil {
			return "", err
		}
	}
	s.Close()

	q := guest.Request{Op: "start", Takeover: takeover, CA: string(d.Identity.CACert()), State: guest.State{
		MeshID: d.Identity.MeshID, Machine: h.Name, Sponsor: d.cfg.Machine, Claude: p.Claude, Path: p.Path,
		Discover: h.Discover, NoAuto: h.Auto == sshhost.AutoOff, IdleExit: d.cfg.GuestIdleExit.Milliseconds(),
	}}
	if s := d.Mesh.SponsorOf(h.Name); s != d.cfg.Machine {
		q.Elsewhere = s
	}
	if h.ForwardLogins {
		q.Logins = agent.Logins(p.Agents, os.Environ())
	}
	if h.ForwardSettings {
		b, err := os.ReadFile(filepath.Join(d.cfg.Home, "claude-settings.json"))
		if err != nil && !(h.ForwardLogins && errors.Is(err, os.ErrNotExist)) { // there may be only other agents to log in
			return "", sshhost.Errorf(sshhost.CodeBootstrap, "forward_settings is on, but: %v", err)
		}
		q.Settings = string(b)
	}
	var r guest.Reply
	conn, _, err := c.Serve(ctx, p.Base, sha, q, &r)
	if err != nil {
		return "", err
	}
	conn.Close()
	if r.Code != "" {
		return "", sshhost.Errorf(r.Code, "%s: %s", h.Name, r.Error)
	}
	st.mu.Lock()
	st.base, st.sha, st.attached = p.Base, sha, true
	st.mu.Unlock()
	err = d.Mesh.AddGuest(h.Name, d.Identity.GuestClientTLS(h.Name, r.Pin), g.dialer(h, st))
	if err != nil {
		return "", sshhost.Errorf(sshhost.CodeBadRequest, "%v", err)
	}
	wctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err := d.Mesh.WaitLinked(wctx, h.Name); err != nil {
		g.detach(h.Name)
		return "", sshhost.Errorf(sshhost.CodeBootstrap, "the guest on %s started, but the link to it did not come up: %v", h.Name, err)
	}
	if err := g.table.SetPin(h.Name, r.Pin); err != nil {
		d.log.Warn("SSH host table not saved", "err", err)
	}
	how := "guest attached"
	if r.Started {
		how = "guest started"
	}
	if sent {
		how += ", rsap sent"
	}
	switch {
	case r.Was != "":
		g.audit(audit.OpGuestTakeover, h.Name, "from "+r.Was, nil)
	case r.Started:
		g.audit(audit.OpGuestStart, h.Name, how, nil)
	default:
		g.audit(audit.OpGuestAttach, h.Name, "", nil)
	}
	return how, nil
}

func (g *guests) dialer(h sshhost.Host, st *hostState) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		st.mu.Lock()
		base, sha, sock := st.base, st.sha, st.sock
		st.mu.Unlock()
		return g.client(h, sock).Attach(ctx, base, sha)
	}
}

// binary is the rsap for a platform: this one, or the same release's (P35-R7).
func (g *guests) binary(ctx context.Context, goos, goarch string) (path, sha string, err error) {
	if goos == runtime.GOOS && goarch == runtime.GOARCH {
		path, err = os.Executable()
	} else if g.d.cfg.FetchBinary == nil {
		err = fmt.Errorf("no rsap for %s/%s at hand", goos, goarch)
	} else {
		path, err = g.d.cfg.FetchBinary(ctx, goos, goarch)
	}
	if err == nil {
		sha, err = sshhost.Checksum(path)
	}
	if err != nil {
		err = sshhost.Errorf(sshhost.CodeBootstrap, "%v", err)
	}
	return path, sha, err
}

func (g *guests) detach(name string) {
	st := g.state(name)
	st.mu.Lock()
	st.attached = false
	st.mu.Unlock()
	g.d.Mesh.RemoveGuest(name)
}

// run attaches again to the guests this machine had, and lets go of those that another member has taken over and of
// ad hoc ones nobody uses.
func (g *guests) run(ctx context.Context) {
	next := map[string]time.Time{}
	wait := map[string]time.Duration{}
	tick := make(chan struct{}, 1)
	defer wheel.Every(2*time.Second, func() {
		if !g.table.Idle() {
			select {
			case tick <- struct{}{}:
			default:
			}
		}
	})()
	for {
		for _, h := range g.table.All() {
			if g.d.Mesh.IsMember(h.Name) { // another member promoted it: it is no host any more
				g.d.log.Info("the SSH host is a machine of the mesh now", "host", h.Name)
				g.detach(h.Name)
				_ = g.table.Remove(h.Name)
				g.d.Mesh.AnnounceHosts()
				continue
			}
			if h.Pin == "" {
				continue
			}
			st := g.state(h.Name)
			st.mu.Lock()
			attached, used := st.attached, st.used
			st.mu.Unlock()
			if attached {
				delete(wait, h.Name)
				if s := g.d.Mesh.SponsorOf(h.Name); s != "" && s != g.d.cfg.Machine {
					g.d.log.Warn("another machine took over an SSH guest", "host", h.Name, "sponsor", s)
					g.detach(h.Name)
					_ = g.table.SetPin(h.Name, "")
				} else if h.AdHoc && g.sessions(h.Name) > 0 {
					st.mu.Lock()
					st.used = time.Now()
					st.mu.Unlock()
				} else if idle := g.d.cfg.GuestIdleExit; h.AdHoc && idle > 0 && time.Since(used) > idle {
					g.detach(h.Name)
					_ = g.table.Remove(h.Name)
				}
				continue
			}
			if time.Now().Before(next[h.Name]) {
				continue
			}
			w := min(max(2*wait[h.Name], 15*time.Second), 5*time.Minute)
			wait[h.Name], next[h.Name] = w, time.Now().Add(w)
			g.d.goRun(func() {
				if _, err := g.ensure(ctx, h.Name, "", false); codeOf(err) == sshhost.CodeBusy {
					_ = g.table.SetPin(h.Name, "") // no longer ours
				}
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
	}
}

// sessions counts the sessions of a machine that have not ended.
func (g *guests) sessions(machine string) (n int) {
	for _, e := range g.d.Registry.Snapshot().All() {
		if e.Machine == machine && e.Role == entity.RoleBG && e.Status != entity.StatusStopped {
			n++
		}
	}
	return n
}

// Host states (P35-R2).
const (
	HostCold        = "cold"
	HostWarm        = "warm"
	HostUnreachable = "unreachable"
)

// SSHHostRow is one host of `rsap ssh ls`.
type SSHHostRow struct {
	sshhost.Host
	State    string `json:"state"`
	Sponsor  string `json:"sponsor"` // the machine it is registered on, or that runs its guest
	Sessions int    `json:"sessions"`
	Error    string `json:"error,omitempty"`
}

func (g *guests) rows() []SSHHostRow {
	var out []SSHHostRow
	have := map[string]bool{}
	for _, h := range g.table.All() {
		have[h.Name] = true
		r := SSHHostRow{Host: h, State: HostCold, Sponsor: g.d.cfg.Machine, Sessions: g.sessions(h.Name)}
		st := g.state(h.Name)
		st.mu.Lock()
		attached, err := st.attached, st.err
		st.mu.Unlock()
		if err != nil {
			r.Error, r.State = err.Error(), HostUnreachable
		}
		if g.d.Mesh.Linked(h.Name) {
			r.State, r.Error = HostWarm, ""
		} else if attached {
			r.State = HostUnreachable
			if why := g.d.Mesh.DialErrors()["guest "+h.Name]; why != "" {
				r.Error = why
			}
		} else if s := g.d.Mesh.SponsorOf(h.Name); s != "" && slices.Contains(g.d.Mesh.Reach(), h.Name) {
			r.State, r.Sponsor = HostWarm, s
		}
		r.Pin = ""
		out = append(out, r)
	}
	reach := g.d.Mesh.Reach()
	for name, sponsor := range g.d.Mesh.HostsOf() {
		if have[name] || g.d.Mesh.IsMember(name) {
			continue
		}
		r := SSHHostRow{Host: sshhost.Host{Name: name}, State: HostCold, Sponsor: sponsor, Sessions: g.sessions(name)}
		if slices.Contains(reach, name) {
			r.State = HostWarm
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// target turns the --machine of a spawn into a machine name, starting a guest first when that needs one. via tells
// the caller what was done.
func (d *Daemon) sshTarget(ctx context.Context, machine, sock string, fromCLI bool) (name, via string, err error) {
	if d.guests == nil {
		return machine, "", nil
	}
	name = machine
	registered := false
	switch {
	case sshconn.Is(machine):
		if !fromCLI && !d.cfg.AllowAdhoc {
			return "", "", sshhost.Errorf(sshhost.CodeAdhoc, "SSH destinations that are not registered are off for Agent calls: register the host with `rsap ssh add NAME DEST`, or set ssh.allow_adhoc")
		}
		h, err := sshhost.AdHoc(machine)
		if err != nil {
			return "", "", sshhost.Errorf(sshhost.CodeBadRequest, "%v", err)
		}
		for _, k := range d.guests.table.All() { // registered already, under another name
			if k.Dest == h.Dest && k.Port == h.Port {
				h = k
			}
		}
		if old, ok := d.guests.table.Get(h.Name); ok && (old.Dest != h.Dest || old.Port != h.Port) {
			return "", "", sshhost.Errorf(sshhost.CodeBadRequest, "the name %s is taken by another host: register this one with `rsap ssh add`", h.Name)
		} else if !ok {
			if err := d.guests.table.Put(h); err != nil {
				return "", "", sshhost.Errorf(sshhost.CodeBadRequest, "%v", err)
			}
		}
		name = h.Name
	case strings.HasPrefix(machine, "ssh:"):
		name, registered = strings.TrimPrefix(machine, "ssh:"), true
	}
	if h, ok := d.guests.table.Get(name); ok && !(d.Mesh.SponsorOf(name) != "" && slices.Contains(d.Mesh.Reach(), name)) {
		how, err := d.guests.ensure(ctx, name, sock, false)
		if err != nil {
			if h.AdHoc && h.Pin == "" {
				_ = d.guests.table.Remove(name)
			}
			return "", "", err
		}
		if how != "" {
			return name, "via ssh (" + how + ")", nil
		}
		return name, "via ssh", nil
	} else if ok {
		if s := d.Mesh.SponsorOf(name); s != d.cfg.Machine {
			return name, "via ssh from " + s, nil
		}
		return name, "via ssh", nil
	}
	if s := d.Mesh.HostSponsor(name); s != "" {
		if !slices.Contains(d.Mesh.Reach(), name) {
			// Asking for the inventory makes the member that has the host start its guest.
			ictx, cancel := context.WithTimeout(ctx, sshhost.BootstrapTimeout)
			defer cancel()
			if _, err := d.RPCClient.Inventory(ictx, name); err != nil {
				return "", "", err
			}
			d.waitReach(ctx, name, 10*time.Second)
		}
		return name, "via ssh from " + s, nil
	}
	if registered {
		return "", "", sshhost.Errorf(sshhost.CodeUnknown, "%q is not a registered SSH host (see `rsap ssh ls`)", name)
	}
	return name, "", nil
}

func (d *Daemon) waitReach(ctx context.Context, name string, most time.Duration) {
	for end := time.Now().Add(most); time.Now().Before(end) && ctx.Err() == nil; time.Sleep(50 * time.Millisecond) {
		if slices.Contains(d.Mesh.Reach(), name) {
			return
		}
	}
}

// coldAuto starts a guest for `--machine auto` when nothing else fits: the first host whose auto is "cold" that can
// be started (P35-R5).
func (d *Daemon) coldAuto(ctx context.Context, sock string, exclude []string) (name, via string) {
	if d.guests == nil {
		return "", ""
	}
	for _, h := range d.guests.table.All() {
		if h.Auto != sshhost.AutoCold || slices.Contains(exclude, h.Name) || d.Mesh.Linked(h.Name) {
			continue
		}
		if how, err := d.guests.ensure(ctx, h.Name, sock, false); err == nil {
			return h.Name, "via ssh (" + how + ")"
		}
	}
	return "", ""
}

// --- the "ssh" admin operation (`rsap ssh …`) -------------------------------------------------

// SSHReply answers it.
type SSHReply struct {
	OpError
	Hosts  []SSHHostRow   `json:"hosts,omitempty"`
	Probe  *sshhost.Probe `json:"probe,omitempty"`
	MeshID string         `json:"mesh_id,omitempty"`
	Note   string         `json:"note,omitempty"`
	Left   []string       `json:"left,omitempty"` // what a purge leaves on the host
}

func sshErr(err error) SSHReply { return SSHReply{OpError: opErr(codeOf(err), "%v", err)} }

func (d *Daemon) sshOp(ctx context.Context, req adminRequest) SSHReply {
	if d.guests == nil {
		return SSHReply{OpError: opErr("not_in_mesh", "this machine is not in a mesh: run `rsap mesh init` or `rsap mesh join` first")}
	}
	g, name := d.guests, req.Machine
	if req.Sub == "ls" {
		return SSHReply{Hosts: g.rows(), MeshID: d.Identity.MeshID}
	}
	if req.Sub == "add" {
		if req.Host == nil {
			return SSHReply{OpError: opErr("bad_request", "no host")}
		}
		return g.add(*req.Host)
	}
	h, ok := g.table.Get(name)
	if !ok {
		return SSHReply{OpError: opErr("not_found", "no SSH host is registered as %q here (see `rsap ssh ls`)", name)}
	}
	switch req.Sub {
	case "test":
		s, err := g.client(h, req.AgentSock).Open(ctx, "")
		if err != nil {
			return sshErr(err)
		}
		defer s.Close()
		r := SSHReply{Probe: &s.Probe}
		if err := s.Check(); err != nil {
			r.OpError = opErr(codeOf(err), "%v", err)
		}
		return r
	case "attach":
		how, err := g.ensure(ctx, name, req.AgentSock, req.All)
		if err != nil {
			return sshErr(err)
		}
		return SSHReply{Note: how}
	case "rm":
		return g.rm(ctx, h, req.AgentSock, req.All)
	case "promote":
		return g.promote(ctx, h, req.AgentSock, req.Text)
	}
	return SSHReply{OpError: opErr("bad_request", "unknown ssh subcommand %q", req.Sub)}
}

func (g *guests) add(h sshhost.Host) SSHReply {
	h.AdHoc, h.Pin = false, ""
	if err := h.Validate(); err != nil {
		return SSHReply{OpError: opErr("bad_request", "%v", err)}
	}
	if g.d.Mesh.IsMember(h.Name) {
		return SSHReply{OpError: opErr("name_taken", "%s is the name of a machine of the mesh", h.Name)}
	}
	old, had := g.table.Get(h.Name)
	if had {
		h.Pin = old.Pin
	}
	if err := g.table.Put(h); err != nil {
		return SSHReply{OpError: opErr("error", "%v", err)}
	}
	if had && g.d.Mesh.Linked(h.Name) { // the next use starts the guest with the new settings
		g.detach(h.Name)
	}
	st := g.state(h.Name)
	st.mu.Lock()
	st.err = nil
	st.mu.Unlock()
	g.d.Mesh.AnnounceHosts()
	return SSHReply{}
}

func (g *guests) rm(ctx context.Context, h sshhost.Host, sock string, purge bool) SSHReply {
	st := g.state(h.Name)
	st.start.Lock() // until it is forgotten: the loop in run would start the guest again as soon as it is gone
	defer st.start.Unlock()
	var r SSHReply
	if purge {
		ctx, cancel := context.WithTimeout(ctx, sshhost.BootstrapTimeout)
		defer cancel()
		left, err := g.purge(ctx, h, sock)
		if err != nil {
			g.audit(audit.OpGuestPurge, h.Name, "", err)
			return sshErr(err)
		}
		g.audit(audit.OpGuestPurge, h.Name, "", nil)
		r.Left = left
	}
	g.detach(h.Name)
	if err := g.table.Remove(h.Name); err != nil {
		return sshErr(err)
	}
	g.d.Mesh.AnnounceHosts()
	return r
}

func (g *guests) purge(ctx context.Context, h sshhost.Host, sock string) (left []string, err error) {
	if sock == "" {
		st := g.state(h.Name)
		st.mu.Lock()
		sock = st.sock
		st.mu.Unlock()
	}
	c := g.client(h, sock)
	s, err := c.Open(ctx, "")
	if err != nil {
		return nil, err
	}
	defer func() { s.Close() }()
	if s.Probe.Guest != "none" { // its sessions end first, and only the guest can end them
		s.Close()
		if _, err := g.ensureLocked(ctx, h.Name, sock, false); err != nil {
			return nil, err
		}
		if err := g.stopSessions(ctx, h.Name); err != nil {
			return nil, err
		}
		g.detach(h.Name)
		if s, err = c.Open(ctx, ""); err != nil {
			return nil, err
		}
	}
	left, err = s.Purge(ctx)
	return append(left, "the transcripts of its sessions, below ~/.claude/projects"), err
}

func (g *guests) stopSessions(ctx context.Context, machine string) error {
	time.Sleep(time.Second) // a guest that has just been linked announces its sessions
	var ids []entity.ID
	for _, e := range g.d.Registry.Snapshot().All() {
		if e.Machine == machine && e.Role == entity.RoleBG && e.Label != entity.LabelNone && e.Status != entity.StatusStopped {
			ids = append(ids, e.ID)
		}
	}
	for _, id := range ids {
		if r := g.d.stop(ctx, string(id), false); r.Code != "" {
			return sshhost.Errorf(r.Code, "stopping %s: %s", id, r.Error)
		}
	}
	return nil
}

// promote makes the guest a member (P35-R21). The join runs over the SSH connection: the new member need not be able
// to reach anybody.
func (g *guests) promote(ctx context.Context, h sshhost.Host, sock, token string) SSHReply {
	d := g.d
	bad := func(code, format string, a ...any) SSHReply { return SSHReply{OpError: opErr(code, format, a...)} }
	if h.Identity != "" {
		return bad("bad_request", "the link to the new member uses your ssh configuration, which has no place for --identity here: put IdentityFile into ~/.ssh/config, register the host again without --identity, then promote it")
	}
	admit := func(q pki.JoinRequest) (pki.JoinResponse, error) { return d.signer.HandleJoin(q) }
	switch {
	case token == "" && d.signer != nil:
		t, err := d.signer.NewToken(5*time.Minute, 1, []string{"127.0.0.1:7777"})
		if err != nil {
			return sshErr(err)
		}
		token = t
	case token == "":
		return bad("not_signer", "this machine cannot admit members: run `rsap mesh token` on the founder and pass the token with --token")
	default:
		tok, err := pki.ParseToken(token)
		if err != nil || len(tok.Seeds) == 0 {
			return bad("bad_request", "bad join token")
		}
		admit = func(q pki.JoinRequest) (pki.JoinResponse, error) { return passJoin(ctx, tok, q) }
	}
	st := g.state(h.Name)
	st.start.Lock()
	defer st.start.Unlock()
	if _, err := g.ensureLocked(ctx, h.Name, sock, false); err != nil {
		return sshErr(err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sshhost.BootstrapTimeout)
	defer cancel()
	st.mu.Lock()
	base, sha := st.base, st.sha
	st.mu.Unlock()
	var hello, r guest.Reply
	q := guest.Request{Op: "promote", Token: token, State: guest.State{MeshID: d.Identity.MeshID, Machine: h.Name, Sponsor: d.cfg.Machine}}
	conn, br, err := g.client(h, sock).Serve(ctx, base, sha, q, &hello)
	if err != nil {
		return sshErr(err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if hello.Code != "" {
		return bad(hello.Code, "%s: %s", h.Name, hello.Error)
	}
	if hello.Join == nil {
		return bad(sshhost.CodeBootstrap, "%s did not ask to join", h.Name)
	}
	resp, err := admit(*hello.Join)
	if err != nil {
		return bad(sshhost.CodeBootstrap, "%s was not admitted: %v", h.Name, err)
	}
	b, _ := json.Marshal(resp)
	// From here on it is becoming a member: the guest daemon stops and a member starts under the same name.
	d.Mesh.RemoveGuest(h.Name)
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return bad(sshhost.CodeBootstrap, "%s: %v", h.Name, err)
	}
	if err := sshhost.ReadReply(br, &r); err != nil {
		return bad(sshhost.CodeBootstrap, "%s joined, but did not say how its start went: %v", h.Name, err)
	}
	if r.Code != "" {
		g.audit(audit.OpGuestPromote, h.Name, "", errors.New(r.Error))
		return bad(r.Code, "%s: %s", h.Name, r.Error)
	}
	t, _ := h.Target()
	t.MeshPort = r.Port
	peer := mesh.Peer{Machine: h.Name, Addr: t.String()}
	mc, err := LoadMeshConfig(d.cfg.MeshFile())
	if err == nil {
		mc.Peers = append(slices.DeleteFunc(mc.Peers, func(p mesh.Peer) bool { return p.Machine == h.Name }), peer)
		err = SaveMeshConfig(d.cfg.MeshFile(), mc)
	}
	if err != nil {
		return sshErr(err)
	}
	st.mu.Lock()
	st.attached = false
	st.mu.Unlock()
	_ = g.table.Remove(h.Name)
	d.Mesh.AddPeer(peer)
	d.Mesh.AnnounceHosts()
	g.audit(audit.OpGuestPromote, h.Name, "", nil)
	wctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err := d.Mesh.WaitLinked(wctx, h.Name); err != nil {
		return bad(sshhost.CodeUnreachable, "%s is a member now, but the link to it did not come up: %v", h.Name, d.Mesh.DialErrors()[peer.Addr])
	}
	return SSHReply{Note: r.Note}
}

// passJoin asks the founder that a token names to admit the machine behind q.
func passJoin(ctx context.Context, tok pki.Token, q pki.JoinRequest) (resp pki.JoinResponse, err error) {
	for _, seed := range tok.Seeds {
		addr, aerr := JoinAddr(seed)
		if aerr != nil {
			err = aerr
			continue
		}
		var raw net.Conn
		if sshconn.Is(addr) {
			raw, err = sshconn.Dial(ctx, addr)
		} else {
			raw, err = (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", addr)
		}
		if err != nil {
			continue
		}
		_ = raw.SetDeadline(time.Now().Add(joinForwardTime))
		c := tls.Client(raw, pki.JoinClientTLS(tok))
		resp, err = pki.JoinOverConn(c)(q)
		c.Close()
		if err == nil {
			return resp, nil
		}
	}
	return resp, err
}
