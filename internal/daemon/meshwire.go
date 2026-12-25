package daemon

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/mesh"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/router"
	"github.com/jymchng/remote-subagent-plugin/internal/rpc"
	"github.com/jymchng/remote-subagent-plugin/internal/spool"
	"github.com/jymchng/remote-subagent-plugin/internal/sshconn"
)

// MeshConfig is Home/mesh.json: written by `rsap mesh init|join`, read by the daemon.
type MeshConfig struct {
	Listen string      `json:"listen,omitempty"` // "host:port" this machine accepts links on, or ListenNone
	Peers  []mesh.Peer `json:"peers,omitempty"`  // machines to dial: "host:port" or "ssh://[user@]host[:port][/mesh-port]"
}

// ListenNone in MeshConfig.Listen makes a machine outbound-only (PRD-32 P32-R1).
const ListenNone = "none"

// meshListen is where this machine accepts links, and whether it accepts none on purpose.
func (d *Daemon) meshListen(mc MeshConfig) (addr string, none bool) {
	addr = d.cfg.MeshListen
	if addr == "" {
		addr = mc.Listen
	}
	if addr == ListenNone {
		return "", true
	}
	return addr, false
}

// LoadMeshConfig reads Home/mesh.json; a missing file is an empty config.
func LoadMeshConfig(path string) (MeshConfig, error) {
	var c MeshConfig
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// SaveMeshConfig writes Home/mesh.json (0600) atomically.
func SaveMeshConfig(path string, c MeshConfig) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// openMesh loads the identity and opens the stores when this machine is in a mesh, and points
// the router at the mesh for entities other machines own. A machine without an identity is a
// one-machine daemon and rc is left alone.
func (d *Daemon) openMesh(rc *router.Config) error {
	load := func() (*pki.Identity, error) { return pki.Load(d.cfg.Home) }
	if g := d.cfg.Guest; g != nil {
		load = func() (*pki.Identity, error) { return pki.LoadGuest(d.cfg.Home, g.MeshID, d.cfg.Machine) }
	}
	id, err := load()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil // not in a mesh
		}
		return fmt.Errorf("daemon: mesh identity: %w", err)
	}
	if id.Machine != d.cfg.Machine {
		return fmt.Errorf("daemon: this machine is %q but the mesh identity in %s is for %q (set RSAP_MACHINE)", d.cfg.Machine, d.cfg.Home, id.Machine)
	}
	d.Identity = id
	// The founder holds the CA key. Its signer shares d.Identity, so a renewed certificate is used by
	// the join listener too.
	if sm, err := pki.LoadMesh(d.cfg.Home); err == nil && d.cfg.Guest == nil {
		sm.Self = id
		d.signer = sm
	}
	d.Spool, err = spool.Open(d.cfg.SpoolDir(), spool.Options{MinFreeDisk: d.cfg.SpoolMinFree})
	if err != nil {
		return fmt.Errorf("daemon: spool: %w", err)
	}
	d.Dedup, err = spool.OpenDedup(d.cfg.DedupDir(), spool.DedupOptions{})
	if err != nil {
		return fmt.Errorf("daemon: dedup: %w", err)
	}
	rc.Remote = func(to, sender entity.Entity, line []byte, hops int, msgID string) (router.Code, string) {
		if d.Mesh == nil {
			return router.Unreachable, "mesh not started"
		}
		d.talkers.add(string(sender.ID))
		res, detail := d.Mesh.SendID(to.ID, sender.ID, line, hops, msgID)
		return router.Code(res), detail
	}
	return nil
}

// buildMesh creates the Mesh object (links start in Start).
func (d *Daemon) buildMesh() error {
	if d.Identity == nil {
		return nil
	}
	mc, err := LoadMeshConfig(d.cfg.MeshFile())
	if err != nil {
		return err
	}
	peers := append([]mesh.Peer(nil), d.cfg.MeshPeers...)
	peers = append(peers, mc.Peers...)
	listen, noListen := d.meshListen(mc)
	d.RPC = rpc.NewServer(rpc.ServerConfig{
		Machine: d.cfg.Machine, Spawner: d.Spawner, Registry: d.Registry, WorkRoot: d.cfg.WorkDir,
		Inventory: d.inventoryLine,
		Trust:     d.trustDir,
		Tracer:    d.tracer,
		Admit:     d.admitRemote,
		Made:      func(dir string) { d.life.madeDir(dir, false) },
		Workspace: d.handleWorkspace,
		Watch: func(id entity.ID, r meshproto.SpawnRequest, replied bool) bool {
			return d.watchSpawn(id, r.Parent, r.Notify, replied)
		},
	})
	cfg := mesh.Config{
		Machine: d.cfg.Machine, MeshID: d.Identity.MeshID, Build: "rsap",
		Registry: d.Registry, Spool: d.Spool, Dedup: d.Dedup, Logger: d.log, Tracer: d.tracer,
		Peers: peers, ListenAddr: listen, GrantsFile: d.cfg.GrantsFile(), Ready: d.settled,
		NoListen: noListen, ReachEvery: d.cfg.ReachEvery, JoinRPC: d.joinRPC,
		OnOutcome: d.meshOutcome, OnMoved: func(m spool.Message, to entity.ID) { d.receipts.moved(m.MsgID, string(m.Dest), string(to)) }, Seen: d.seenHere,
		Revocations: func() []byte {
			l := d.Identity.LoadRevocations()
			if l.Version == 0 {
				return nil
			}
			b, _ := json.Marshal(l)
			return b
		},
		StoreRevocations: func(raw []byte) (bool, error) {
			var l pki.RevocationList
			if err := json.Unmarshal(raw, &l); err != nil {
				return false, err
			}
			return d.Identity.StoreRevocations(l)
		},
		SignRenewal: d.signRenewal(),
		SignFrame:   d.Identity.SignFrame, VerifyFrame: d.Identity.VerifyFrame,
		ClientTLS: d.Identity.ClientTLS, ServerTLS: d.Identity.ServerTLS(), PeerName: pki.PeerName,
		Local: mesh.Local{
			Deliver:     d.deliverLocal,
			DeliverMany: d.deliverLocalMany,
			Paced:       func() bool { return d.Router.Paced() },
			Inventory:   d.inventoryLine,
			Server:      d.RPC,
		},
	}
	if d.cfg.Guest != nil {
		if err := d.guestMesh(&cfg); err != nil {
			return err
		}
	} else {
		d.guests = newGuests(d)
		cfg.Hosts, cfg.EnsureGuest = d.guests.names, d.guests.ensureFor
	}
	if d.cfg.MeshLink != nil {
		d.cfg.MeshLink(&cfg)
	}
	d.Mesh, err = mesh.New(cfg)
	if err != nil {
		return err
	}
	d.RPCClient = rpc.NewClient(d.Mesh.Call)
	return nil
}

// deliverLocal hands a line that arrived from another machine to this machine's router, naming
// the remote sender by entity ID, and reports the router's result code.
func (d *Daemon) deliverLocal(ctx context.Context, to entity.ID, line []byte, env mesh.DeliverEnv) (string, string) {
	t0 := time.Now()
	// Not cancelled when the link drops: the origin sends the line again, and that joins this one.
	out := d.Router.HandleEnv(context.WithoutCancel(ctx), string(to), line, router.Envelope{Hops: env.Hops, Sender: env.From, MsgID: env.MsgID})
	d.routerLatency.Since(t0)
	d.talkers.add(string(env.From))
	d.talkers.add(string(to))
	var r struct {
		Result string `json:"result"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return "unreachable", "bad router result"
	}
	if code, detail, yes := d.refused(string(to), r.Result); yes {
		return mesh.ResultUnknownDestination, code + ": " + detail // or it would be sent again and again
	}
	return r.Result, r.Detail
}

// deliverLocalMany is deliverLocal for several lines to one session, submitted together so that those which wait
// for its next delivery slot are merged (PRD-23).
func (d *Daemon) deliverLocalMany(ctx context.Context, to entity.ID, lines []mesh.DeliverLine) []mesh.DeliverResult {
	ctx = context.WithoutCancel(ctx) // as in deliverLocal
	t0 := time.Now()
	out := make([]mesh.DeliverResult, len(lines))
	group := &router.Group{}
	var wg sync.WaitGroup
	wg.Add(len(lines))
	for i, l := range lines {
		d.Router.SubmitFunc(ctx, string(to), l.Line, router.Envelope{Hops: l.Env.Hops, Sender: l.Env.From, MsgID: l.Env.MsgID, Group: group}, func(r router.Result) {
			out[i] = mesh.DeliverResult{Result: string(r.Result), Detail: r.Detail}
			if code, detail, yes := d.refused(string(to), string(r.Result)); yes {
				out[i] = mesh.DeliverResult{Result: mesh.ResultUnknownDestination, Detail: code + ": " + detail}
			}
			d.routerLatency.Since(t0)
			d.talkers.add(string(l.Env.From))
			d.talkers.add(string(to))
			wg.Done()
		})
	}
	wg.Wait()
	return out
}

func (d *Daemon) inventoryLine() (string, []byte) {
	rec := d.Inventory.Current()
	rec.Room = d.life.free()
	b, _ := json.Marshal(rec)
	return rec.Line(), b
}

// trustDir marks dir trusted for claude in ~/.claude.json (REQUIREMENTS #14). Only ever called
// with the daemon's own default work dir for a session, never a directory a peer named.
func (d *Daemon) trustDir(dir string) error { return trustClaudeDir(dir) }

// parseSize reads "16g", "512m", "2048" (bytes) into bytes; "" or junk is 0.
func parseSize(s string) int64 {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return 0
	}
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "g"), strings.HasSuffix(s, "gb"), strings.HasSuffix(s, "gib"):
		mult, s = 1<<30, strings.TrimRight(s, "gib")
	case strings.HasSuffix(s, "m"), strings.HasSuffix(s, "mb"), strings.HasSuffix(s, "mib"):
		mult, s = 1<<20, strings.TrimRight(s, "mib")
	case strings.HasSuffix(s, "k"), strings.HasSuffix(s, "kb"), strings.HasSuffix(s, "kib"):
		mult, s = 1<<10, strings.TrimRight(s, "kib")
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || n < 0 {
		return 0
	}
	return int64(n * float64(mult))
}

// MeshReply answers the "mesh" admin op (`rsap mesh ls`).
type MeshReply struct {
	InMesh   bool               `json:"in_mesh"`
	Machine  string             `json:"machine"`
	MeshID   string             `json:"mesh_id,omitempty"`
	Listen   string             `json:"listen,omitempty"`
	Machines []mesh.MachineInfo `json:"machines,omitempty"`
	Queued   int                `json:"queued"`
	CertEnds string             `json:"cert_expires,omitempty"`
	CertErr  string             `json:"cert_renew_error,omitempty"` // why the last renewal attempt failed
	// Reachable: can other machines dial this one? "yes", "no" (outbound-only) or "unknown" (PRD-32).
	Reachable  string            `json:"reachable,omitempty"`
	DialErrors map[string]string `json:"dial_errors,omitempty"` // configured peers that cannot be dialled, and why
}

func (d *Daemon) meshStatus() MeshReply {
	r := MeshReply{Machine: d.cfg.Machine}
	if d.Mesh == nil {
		return r
	}
	r.InMesh, r.MeshID, r.Listen = true, d.Identity.MeshID, d.Mesh.ListenAddr()
	r.Machines = d.Mesh.Machines()
	r.Queued = d.Spool.Stats().TotalDepth
	r.CertEnds, r.CertErr = d.certStatus()
	r.Reachable, r.DialErrors = d.Mesh.Reachable(), d.Mesh.DialErrors()
	return r
}

// JoinAddr is where a founder accepts `rsap mesh join`: the mesh listen address with the port
// plus one. The token's seed carries the mesh address; the joiner derives this from it.
func JoinAddr(meshAddr string) (string, error) {
	if sshconn.Is(meshAddr) {
		t, err := sshconn.Parse(meshAddr)
		if err != nil {
			return "", err
		}
		if t.MeshPort++; t.MeshPort > 65535 {
			return "", fmt.Errorf("bad port in %q", meshAddr)
		}
		return t.String(), nil
	}
	host, port, err := net.SplitHostPort(meshAddr)
	if err != nil {
		return "", err
	}
	n, err := strconv.Atoi(port)
	if err != nil || n <= 0 || n >= 65535 {
		return "", fmt.Errorf("bad port in %q", meshAddr)
	}
	return net.JoinHostPort(host, strconv.Itoa(n+1)), nil
}

// listenJoin binds the founder's join port. It is called from Start BEFORE it returns, so that
// when `rsap up` reports the daemon is up, `rsap mesh join` can already connect (a listener
// started in a goroutine left a window in which the port refused). It returns nil, nil on a
// machine that is not a founder (no CA key) or has no mesh listen address.
func (d *Daemon) listenJoin() (net.Listener, *pki.Mesh, error) {
	m := d.signer
	if m == nil {
		return nil, nil, nil // not the founder
	}
	mc, _ := LoadMeshConfig(d.cfg.MeshFile()) // buildMesh has reported a bad file
	listen, _ := d.meshListen(mc)
	if listen == "" {
		return nil, nil, nil
	}
	var addr string
	if strings.HasSuffix(listen, ":0") {
		addr = listen // tests: any free port (the join port is normally the mesh port + 1)
	} else {
		var err error
		if addr, err = JoinAddr(listen); err != nil {
			return nil, nil, fmt.Errorf("join listener: %w", err)
		}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("join listener on %s: %w", addr, err)
	}
	d.joinAddr = ln.Addr().String()
	return ln, m, nil
}

// serveJoin answers join requests on ln. Each connection is bounded in time and size and handled
// one at a time, so a stalled client cannot hold the listener (PRD-04). Tokens are single-use and
// expire, so this port being reachable is the intended exposure.
func (d *Daemon) serveJoin(ctx context.Context, ln net.Listener, m *pki.Mesh) {
	d.goRun(func() { <-ctx.Done(); ln.Close() })
	cfg := m.JoinServerTLS()
	// Each connection is served on its own, at most joinConcurrency at once, so a client that
	// connects and sends nothing no longer holds up every other join (threat review S-5).
	sem := make(chan struct{}, joinConcurrency)
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			c.Close()
			return
		}
		d.goRun(func() {
			defer func() { <-sem }()
			stop := context.AfterFunc(ctx, func() { c.Close() }) // shutdown does not wait out a silent client
			defer stop()
			_ = c.SetDeadline(time.Now().Add(joinDeadline))
			s := tls.Server(c, cfg)
			if err := m.ServeJoin(s); err != nil {
				d.log.Debug("join connection", "err", err)
			}
			s.Close()
		})
	}
}

// joinConcurrency bounds the join connections served at once; joinDeadline is the time one has
// for its handshake, request and reply.
const (
	joinConcurrency = 8
	joinDeadline    = 10 * time.Second
)

// JoinListenAddr is the address join requests are accepted on ("" if not a founder).
func (d *Daemon) JoinListenAddr() string { return d.joinAddr }

// controlAdapter implements hook.Control for the v1 prompt commands (/machines, /list, /kill).
type controlAdapter struct{ d *Daemon }

func (c controlAdapter) Machines(ctx context.Context) string {
	var b strings.Builder
	b.WriteString("Machines (free/total):\n")
	for _, m := range c.d.machineTable() {
		fmt.Fprintf(&b, "  %-16s ram %s/%s  disk %s/%s  load %.1f", m.Name, humanBytes(m.FreeRAM), humanBytes(m.TotalRAM),
			humanBytes(m.FreeDisk), humanBytes(m.TotalDisk), m.Load)
		if len(m.Tags) > 0 {
			fmt.Fprintf(&b, "  tags %s", strings.Join(m.Tags, ","))
		}
		b.WriteString("\n")
	}
	if c.d.Mesh == nil {
		b.WriteString("(this machine is not in a mesh: only the local machine is listed)\n")
	}
	return b.String()
}

func (c controlAdapter) List(ctx context.Context) string {
	var b strings.Builder
	b.WriteString(c.Machines(ctx))
	b.WriteString("\nSessions:\n")
	n := 0
	for _, e := range c.d.Registry.Snapshot().All() {
		if e.Role == entity.RoleExt || e.MovedTo() != "" {
			continue
		}
		n++
		fmt.Fprintf(&b, "  @%s  %s  [%s]  %s  uds:%s\n", e.ID, e.Alias, e.Label, e.Status, c.d.Peers.SocketFor(*e))
	}
	if n == 0 {
		b.WriteString("  (none)\n")
	}
	return b.String()
}

func (c controlAdapter) Stop(ctx context.Context, addr string, caller entity.ID) string {
	if g, ok := groupOf(addr); ok {
		return stopGroupText(c.d.stopGroup(ctx, g, stopper{session: true, id: caller}, false))
	}
	r := c.d.stop(ctx, addr, false)
	if r.Result == "" {
		return fmt.Sprintf("Could not stop %s: %s (%s).", addr, r.Error, r.Code)
	}
	return fmt.Sprintf("Remote session %s: %s.", firstNonEmpty(r.Alias, r.ID), r.Result)
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

func humanBytes(n int64) string {
	const g = 1 << 30
	if n >= g {
		return fmt.Sprintf("%.1fG", float64(n)/g)
	}
	return fmt.Sprintf("%dM", n>>20)
}
