// Package daemon wires the W1 packages into one process (PRD-02): registry, discovery,
// inventory, spawner, router, peer sockets, the loopback hook server and the admin socket.
// It holds no logic of its own beyond adapting one package's types to another's.
package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/jymchng/remote-subagent-plugin/internal/agent"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/config"
	"github.com/jymchng/remote-subagent-plugin/internal/discover"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/hook"
	"github.com/jymchng/remote-subagent-plugin/internal/inventory"
	"github.com/jymchng/remote-subagent-plugin/internal/mesh"
	"github.com/jymchng/remote-subagent-plugin/internal/obs"
	"github.com/jymchng/remote-subagent-plugin/internal/peers"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/router"
	"github.com/jymchng/remote-subagent-plugin/internal/rpc"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
	"github.com/jymchng/remote-subagent-plugin/internal/spool"
)

// Config is everything the daemon needs. Only Machine and Home are required.
type Config struct {
	Machine string // this machine's name (entity.ValidMachine)
	Home    string // RSAP_HOME, e.g. ~/.rsap; sockets, token and port live under it

	ClaudeBin string // default "claude"
	// Agents are the programs of the other coding agents by name ("": the usual one, "off": not used); nil: none are
	// used. AgentMCP is the command of RSAP's MCP server for them (PRD-37).
	Agents       map[string]string
	AgentMCP     []string
	ClaudeHome   string // default ~/.claude
	SettingsFile string // passed to `claude --bg --settings`
	WorkDir      string // default Home/work

	Tags []string // operator tags of this machine; they ride in its inventory (`--tag`, `--machine auto`)

	MaxEntities int // refuse spawns once the registry holds this many sessions; 0 = spawn.DefaultMaxEntities
	// SpoolMinFree is the free disk below which the spool refuses new messages (disk_low); 0 =
	// the spool's default, 512 MiB. RSAP_SPOOL_MIN_FREE sets it (fault injection: a value above
	// the free space makes the disk count as full).
	SpoolMinFree uint64
	// ReachEvery is how often peers are asked to dial this machine back (PRD-32 P32-R2); 0: never.
	ReachEvery time.Duration

	HookAddr string // loopback address for the PreToolUse hook, default 127.0.0.1:47318; "127.0.0.1:0" picks a port

	Logger *slog.Logger
	// LogControl changes the logger's level and payload switch at runtime (`rsap log-level`); it
	// must be the control the Logger was built with (obs.NewLogger). nil: a fresh one, which then
	// only changes the level of nothing.
	LogControl *obs.LogControl
	LogFile    string      // the JSON log file, read by `rsap trace` for events no longer in memory
	Obs        *obs.Config // observability settings; nil: read Home/config.json

	// Settings is config.toml and the environment as the daemon was started with them; Reload
	// compares the next load with it. nil: loaded from Home at New.
	Settings *config.Settings

	// Mesh (W2). Mesh is used only when Home/pki holds this machine's identity (`rsap mesh init`
	// or `rsap mesh join`); without it the daemon is a one-machine daemon, as in W1.
	MeshListen string             // "host:port" to accept links on; "" = do not listen
	MeshPeers  []mesh.Peer        // machines to dial; also read from Home/mesh.json
	MeshLink   func(*mesh.Config) // test seam: adjust the mesh config (shorter timeouts)

	// Guest makes this daemon an SSH guest (PRD-35, guestmode.go): no mesh identity of its own, no hook server, no port.
	Guest *GuestMode
	// AllowAdhoc lets Agent calls name ssh:// destinations, and GuestIdleExit is how long a guest without sessions and
	// without its sponsor stays (ssh.* settings). FetchBinary returns the release binary of this version for another
	// platform.
	AllowAdhoc    bool
	Tree          TreeLimits // of nested spawning (PRD-29); zero values: the defaults
	GuestIdleExit time.Duration
	FetchBinary   func(ctx context.Context, goos, goarch string) (path string, err error)

	// Test seams.
	SpawnerConfig func(*spawn.Config) // may adjust the spawner config (e.g. a fake claude)
	DiscoverEvery time.Duration       // default 1s
	NoDiscover    bool
	RenewEvery    time.Duration // how often to check whether the certificate is due for renewal, default 1 min
}

// Paths derived from Home.
func (c Config) AdminSocket() string  { return filepath.Join(c.Home, "rsapd.sock") }
func (c Config) PeersDir() string     { return filepath.Join(c.Home, "peers") }
func (c Config) TokenFile() string    { return filepath.Join(c.Home, "hook.token") }
func (c Config) PortFile() string     { return filepath.Join(c.Home, "hook.port") }
func (c Config) PIDFile() string      { return filepath.Join(c.Home, "rsapd.pid") }
func (c Config) MeshFile() string     { return filepath.Join(c.Home, "mesh.json") }
func (c Config) SpoolDir() string     { return filepath.Join(c.Home, "spool") }
func (c Config) DedupDir() string     { return filepath.Join(c.Home, "dedup") }
func (c Config) HostsFile() string    { return filepath.Join(c.Home, "ssh-hosts.json") }
func (c Config) GrantsFile() string   { return filepath.Join(c.Home, "alias-grants.json") }
func (c Config) RegistryFile() string { return filepath.Join(c.Home, "registry.db") }

// Daemon is a running instance. Create with New, start with Start, stop with Close.
type Daemon struct {
	agents atomic.Pointer[[]inventory.Agent] // see agentLoop
	tree   treeState
	fan    fanState
	cfg    Config
	log    *slog.Logger

	Registry  *registry.Registry
	Spawner   *spawn.Spawner
	Router    *router.Router
	Peers     *peers.Peers
	Inventory *inventory.Sampler
	Scanner   *discover.Scanner
	Hook      *hook.Handler
	Mesh      *mesh.Mesh // nil on a machine that is not in a mesh
	Spool     *spool.Spool
	Dedup     *spool.Dedup
	Identity  *pki.Identity
	signer    *pki.Mesh // the CA key holder's view; nil on every machine but the founder
	certErr   atomic.Pointer[string]
	inv       invCache
	joinAddr  string
	RPC       *rpc.Server
	RPCClient *rpc.Client

	hookSrv   *hook.Server
	hookLn    net.Listener
	adminLn   net.Listener
	token     []byte
	cancel    context.CancelFunc
	stopSave  func() // final registry save (P07-R8)
	wg        sync.WaitGroup
	closeOnce sync.Once
	started   time.Time

	// observability (obs.go)
	tracer        *obs.Tracer
	metrics       *obs.Registry
	routerLatency *obs.Histogram
	talkers       *talkers
	metricsLn     net.Listener
	metricsSrv    *http.Server
	otel          *obs.OTLP
	clock         func() time.Time // tests: the time health and alerts see
	spoolProbe    string           // tests: the directory the spool health check writes in

	ctx      context.Context // of Start; ends in Close
	joins    joinState       // joins taken for, or through, another machine (joinat.go)
	guests   *guests         // SSH hosts this machine can start guests on (guests.go)
	receipts *receipts       // what became of the messages sent here (receipts.go)
	notify   *notifier       // sessions whose parent waits to hear from them (results.go)
	ws       wsState         // files between machines (workspace.go)
	life     *life           // what ends sessions by itself (policy.go)

	settled chan struct{} // closed after the first reconcile and discovery scan (Start)

	// config reload (reload.go)
	reloadMu sync.Mutex
	settings *config.Settings
}

func New(cfg Config) (*Daemon, error) {
	if !entity.ValidMachine(cfg.Machine) {
		return nil, fmt.Errorf("daemon: invalid machine name %q", cfg.Machine)
	}
	if cfg.Home == "" {
		return nil, errors.New("daemon: Home is required")
	}
	if cfg.HookAddr == "" {
		cfg.HookAddr = "127.0.0.1:47318"
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = filepath.Join(cfg.Home, "work")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
		return nil, err
	}
	// The spool, dedup store and registry are private only because the home is (S-3).
	if changed, err := SecureHome(cfg.Home); err != nil {
		return nil, err
	} else if changed {
		cfg.Logger.Warn("RSAP_HOME was readable by others; made it 0700", "component", "daemon", "home", cfg.Home)
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o755); err != nil { // the spawner's default cwd must exist
		return nil, err
	}
	if cfg.Obs == nil {
		oc, err := obs.LoadConfig(cfg.Home)
		if err != nil {
			cfg.Logger.Warn("config.json ignored", "component", "obs", "err", err)
		}
		cfg.Obs = &oc
	}
	d := &Daemon{cfg: cfg, log: cfg.Logger, Registry: registry.New(cfg.Machine), settings: cfg.Settings, settled: make(chan struct{}), receipts: newReceipts()}
	if d.settings == nil {
		d.settings, _ = config.Load(cfg.Home) // best effort: a bad file was reported by `rsap serve`
	}
	if cfg.Settings != nil {
		d.applyWeights(cfg.Settings) // only a daemon started from config (rsap serve): weights are process-wide
	}
	d.initObs()
	d.notify = newNotifier(d)
	d.life = newLife(d)
	d.fan = newFanState()
	d.ws.cache.Dir = filepath.Join(cfg.Home, "workspaces")
	d.ws.xfer.Dir = filepath.Join(d.ws.cache.Dir, "xfer")
	d.Registry.OnAliasRenamed = func(e entity.Entity, old string) { d.aliasRenamed(e, old) }

	sc := spawn.Config{
		Machine: cfg.Machine, Registry: d.Registry,
		ClaudeBin: cfg.ClaudeBin, ClaudeHome: cfg.ClaudeHome, SettingsFile: cfg.SettingsFile, Cwd: cfg.WorkDir, MaxEntities: cfg.MaxEntities,
		Audit: AuditFor(cfg.Home, cfg.Machine),
	}
	// P07-R4: a local spawn asks the other members to hold the alias before it starts the session.
	// d.Mesh exists by the time a spawn runs; a machine outside a mesh skips the round.
	sc.AliasQuorum = func(ctx context.Context, alias string, id entity.ID) error {
		return d.aliasQuorum(ctx, alias, id)
	}
	sc.AliasRelease = func(alias string, id entity.ID) {
		if d.Mesh != nil {
			d.Mesh.ReleaseAliasGrants(alias, id)
		}
	}
	if cfg.Agents != nil {
		sc.AgentDir, sc.Agents, sc.AgentMCP = filepath.Join(cfg.Home, "agents"), cfg.Agents, cfg.AgentMCP
		sc.AgentEnv = []string{"RSAP_HOME=" + cfg.Home}
		sc.AgentIntro = func(r spawn.Request) string { return agent.Intro(r.With, cfg.Machine, r.Alias, r.Tree.Grant) }
		sc.Logf = func(f string, a ...any) { d.log.Warn(fmt.Sprintf(f, a...), "component", "agents") }
	}
	sc.GrantSettings = d.grantSettings
	sc.OnStop = d.notify.stopped
	sc.OnStart, sc.MakeRoom = d.life.began, d.life.makeRoom
	if cfg.Guest != nil {
		sc.Transport = "ssh"
	}
	if cfg.SpawnerConfig != nil {
		cfg.SpawnerConfig(&sc)
	}
	sp, err := spawn.New(sc)
	if err != nil {
		return nil, fmt.Errorf("daemon: spawner: %w", err)
	}
	d.Spawner = sp

	d.Inventory = inventory.New(inventory.Config{
		Name: cfg.Machine, WorkDir: cfg.WorkDir, Tags: cfg.Tags, NoAuto: cfg.Guest != nil && cfg.Guest.NoAuto,
		Sessions: d.sessionCounts,
		Claude:   claudeVersion(cfg.ClaudeBin),
		Agents:   d.agentList,
	})

	// Peers needs the router as its handler and the router needs Peers.SocketFor. SocketFor
	// only joins a path, so a forwarding handler set after construction breaks the cycle.
	fwd := &forwardHandler{log: d.log, d: d}
	d.Peers = peers.New(peers.Config{
		Dir: cfg.PeersDir(), Machine: cfg.Machine,
		MirrorLocal: true, // W1: a local session reaches another through its peer socket, see peers.Config
		Logf:        func(f string, a ...any) { d.log.Debug(fmt.Sprintf(f, a...), "component", "peers") },
	}, d.Registry, fwd)
	rc := router.Config{
		Registry: d.Registry, Machine: cfg.Machine,
		PeerSocketFor: d.Peers.SocketFor,
		Waker:         d.life, // in front of the spawner: a session may take no more messages
		Other:         d.Spawner.Deliver,
		Before:        d.life.before,
		// @rsap: a session that sends to it gets the live machine table back (PRD-14 P14-R10)
		Control:       func(ctx context.Context) string { return controlAdapter{d}.Machines(ctx) },
		ControlSocket: d.controlSocket(),
		Observe:       d.observeOutcome,
	}
	if err := d.openMesh(&rc); err != nil {
		return nil, err
	}
	d.Router = router.New(rc)
	if cfg.Settings != nil { // as with the weights: only a daemon started from config paces
		d.applyPacing(cfg.Settings)
		d.receipts.setTTL(cfg.Settings.Duration("delivery.receipt_ttl"))
	}
	fwd.set(d.Router)
	if err := d.buildMesh(); err != nil {
		return nil, err
	}

	if !cfg.NoDiscover {
		scan, err := discover.New(discover.Config{
			Registry: d.Registry, Machine: cfg.Machine, ClaudeHome: cfg.ClaudeHome,
			Interval: cfg.DiscoverEvery, Logger: d.log,
			ClaudeVersion: claudeVersion(cfg.ClaudeBin),
		})
		if err != nil {
			return nil, fmt.Errorf("daemon: discover: %w", err)
		}
		d.Scanner = scan
	}

	d.Hook = &hook.Handler{
		Spawner: spawnerAdapter{d}, Machine: cfg.Machine,
		Live:     d.liveEntities,
		PeerPath: d.Peers.SocketFor,
		PeersDir: cfg.PeersDir(),
		Session:  d.sessionByClaudeID,
		Agents:   func() []string { return d.Inventory.Current().AgentNames() },
	}
	d.Hook.Control, d.Hook.FanOut = controlAdapter{d}, d.fanOut
	if d.Mesh != nil { // RemoteClaudeSession exists only on a machine that is in a mesh
		d.Hook.RemoteEnabled = true
		d.Hook.Machines = d.machineTable
		d.Hook.KnownMachine = d.knownMachine
	}
	return d, nil
}

// Start brings everything up. It returns once the admin socket and hook port are listening.
func (d *Daemon) Start(ctx context.Context) error {
	ctx, d.cancel = context.WithCancel(ctx)
	d.ctx = ctx
	d.started = time.Now()

	// A second daemon must fail fast (P02-R1): probe the admin socket now, but only LISTEN on it
	// at the very end of Start. `rsap up` treats a connectable admin socket as "the daemon is
	// ready" (and so do the scripts that run `rsap mesh join` straight after it), and the kernel
	// accepts connections the instant the socket is listening, so listening early reported
	// "up" while the mesh and join ports were still unbound.
	if err := probeAdmin(d.cfg.AdminSocket()); err != nil {
		return err
	}
	var err error

	if d.cfg.Guest == nil {
		if err := d.listenHook(); err != nil {
			return err
		}
	}
	if err := os.WriteFile(d.cfg.PIDFile(), []byte(fmt.Sprint(os.Getpid())+"\n"), 0o600); err != nil {
		return err
	}

	phases := make([]any, 0, 16)
	mark := time.Now()
	phase := func(name string) {
		now := time.Now()
		phases = append(phases, name+"_ms", now.Sub(mark).Milliseconds())
		mark = now
	}
	phase("listeners")
	if err := d.ws.xfer.Reset(); err != nil {
		d.log.Warn("cannot clear old transfers", "err", err)
	}
	if err := d.Peers.Start(ctx); err != nil {
		return fmt.Errorf("daemon: peers: %w", err)
	}
	// P07-R8: restore this machine's own entities, tombstones and clock before reconciling with
	// `claude agents`, which then marks what no longer exists. A bad file is moved aside, never fatal.
	phase("peers")
	if err := d.Registry.Load(d.cfg.RegistryFile()); err != nil {
		d.log.Warn("registry state not restored", "err", err)
	}
	phase("registry_load")
	d.life.load() // before the notifier, which starts to send
	d.notify.load()
	d.stopSave = d.Registry.AutoSave(d.cfg.RegistryFile(), 500*time.Millisecond, func(err error) { d.log.Warn("registry save failed", "err", err) })
	// Reconcile with `claude agents` and the first discovery scan read every session file and
	// probe every session: at 5,000 sessions that is most of a second, and `claude agents`
	// alone takes seconds on a busy machine. The restored registry already names every session,
	// so they run beside the rest of the start, and ready waits for them at most
	// initialSettle (S11: ready in under a second).
	d.goRun(func() {
		t0 := time.Now()
		if _, err := d.Spawner.Reconcile(ctx); err != nil {
			d.log.Warn("reconcile failed", "err", err)
		}
		t1 := time.Now()
		if d.Scanner != nil {
			if err := d.Scanner.ScanOnce(ctx); err != nil {
				d.log.Warn("first scan failed", "err", err)
			}
		}
		d.log.Info("discovery settled", "reconcile_ms", t1.Sub(t0).Milliseconds(), "first_scan_ms", time.Since(t1).Milliseconds(),
			"entities", d.Registry.Snapshot().Len())
		close(d.settled) // the mesh now announces our sessions and may call a destination unknown
		if d.Scanner != nil {
			d.Scanner.Run(ctx)
		}
	})
	if d.Mesh != nil {
		d.renewFounder() // before the listeners: a founder that was off for months starts with a valid certificate
		if err := d.Mesh.Start(ctx); err != nil {
			return fmt.Errorf("daemon: mesh: %w", err)
		}
		d.goRun(func() { d.inventoryLoop(ctx) })
		if d.cfg.Guest != nil {
			d.goRun(func() { d.guestIdle(ctx) })
		} else {
			d.goRun(func() { d.renewLoop(ctx) })
			d.goRun(func() { d.guests.run(ctx) })
		}
		jl, jm, err := d.listenJoin()
		if err != nil {
			return fmt.Errorf("daemon: %w", err)
		}
		if jl != nil {
			d.goRun(func() { d.serveJoin(ctx, jl, jm) })
		}
	}
	d.goRun(func() { d.agentLoop(ctx) })
	d.goRun(func() { d.Inventory.Run(ctx) })
	d.goRun(func() { d.sampleLookups(ctx) })
	d.goRun(func() { d.auditLoop(ctx) })
	d.goRun(func() { d.life.run(ctx) })
	d.goRun(func() { d.sweepGroups(ctx) })
	if d.hookSrv != nil {
		d.goRun(func() { _ = d.hookSrv.Serve(d.hookLn) })
	}
	if err := d.startMetrics(); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	if err := d.startOTel(ctx); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	phase("mesh")
	select { // a small machine is fully discovered when it reports ready
	case <-d.settled:
	case <-time.After(initialSettle):
	case <-ctx.Done():
	}
	phase("settle")
	// Last: from here on `rsap up` reports the daemon as up, so everything else is listening.
	aln, err := listenAdmin(d.cfg.AdminSocket())
	if err != nil {
		return err
	}
	d.adminLn = aln
	d.goRun(func() { d.serveAdmin(ctx) })
	phase("rest")
	d.log.Info("daemon ready", append([]any{"start_ms", time.Since(d.started).Milliseconds(), "entities", d.Registry.Snapshot().Len()}, phases...)...)
	return nil
}

func (d *Daemon) listenHook() (err error) {
	d.token, err = hook.EnsureToken(d.cfg.TokenFile())
	if err != nil {
		return fmt.Errorf("daemon: hook token: %w", err)
	}
	d.hookLn, err = hook.ListenLoopback(d.cfg.HookAddr)
	if err != nil {
		return fmt.Errorf("daemon: hook listener: %w", err)
	}
	d.hookSrv = &hook.Server{Handler: d.Hook, Token: d.token, Health: d.healthJSON}
	return os.WriteFile(d.cfg.PortFile(), []byte(fmt.Sprint(d.hookLn.Addr().(*net.TCPAddr).Port)+"\n"), 0o600)
}

// sampleLookups feeds rsap_registry_lookup_seconds from outside the message path.
func (d *Daemon) sampleLookups(ctx context.Context) {
	t := time.NewTicker(registry.SampleLookupsEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.Registry.SampleLookups(registry.SampleLookupsN)
		}
	}
}

// initialSettle is how long Start waits for reconcile and the first discovery scan before it
// reports ready anyway; they then finish in the background. A machine with a few sessions
// settles well within it; at 5,000 sessions the wait is spent whatever its length (S11).
const initialSettle = 200 * time.Millisecond

func (d *Daemon) goRun(f func()) {
	d.wg.Add(1)
	go func() { defer d.wg.Done(); f() }()
}

// HookURL is where PreToolUse should be POSTed.
func (d *Daemon) HookURL() string {
	if d.hookLn == nil {
		return "" // a guest has none
	}
	return "http://" + d.hookLn.Addr().String() + "/v2/hook/pretooluse"
}

// Token is the bearer token the hook server requires.
func (d *Daemon) Token() []byte { return d.token }

// Close stops everything. It is safe to call more than once.
func (d *Daemon) Close() {
	d.closeOnce.Do(func() {
		if d.Mesh != nil {
			d.Mesh.Leave() // before cancel: cancelling drops the links the announcement needs
		}
		if d.cancel != nil {
			d.cancel()
		}
		if d.hookSrv != nil {
			ctx, c := context.WithTimeout(context.Background(), 5*time.Second)
			_ = d.hookSrv.Shutdown(ctx)
			c()
		}
		if d.adminLn != nil {
			_ = d.adminLn.Close()
		}
		if d.metricsSrv != nil {
			_ = d.metricsSrv.Close()
		}
		d.wg.Wait()
		if d.Mesh != nil {
			d.Mesh.Close()
		}
		if d.stopSave != nil {
			d.stopSave()
		}
		d.Peers.Close()
		d.Router.Close()
		d.Spawner.Close()
		if d.Spool != nil {
			d.Spool.Close()
		}
		if d.Dedup != nil {
			d.Dedup.Close()
		}
		_ = os.Remove(d.cfg.AdminSocket())
		_ = os.Remove(d.cfg.PIDFile())
		_ = os.Remove(d.cfg.PortFile())
	})
}

// --- adapters -------------------------------------------------------------------------

func (d *Daemon) liveEntities() []entity.Entity {
	all := d.Registry.Snapshot().All()
	out := make([]entity.Entity, 0, len(all))
	for _, e := range all {
		if e.Role == entity.RoleExt || e.Status == entity.StatusUnreachable || e.MovedTo() != "" {
			continue
		}
		out = append(out, *e)
	}
	return out
}

func (d *Daemon) sessionByClaudeID(id string) (entity.Entity, bool) {
	for _, e := range d.Registry.Snapshot().All() {
		if e.SessionID == id {
			return *e, true
		}
	}
	return entity.Entity{}, false
}

func (d *Daemon) sessionCounts() inventory.SessionCounts {
	var c inventory.SessionCounts
	for _, e := range d.Registry.Snapshot().All() {
		switch e.Status {
		case entity.StatusBusy:
			c.Busy++
		case entity.StatusIdle:
			c.Idle++
		}
	}
	return c
}

// spawnerAdapter maps hook.SpawnRequest/Result onto internal/spawn.
type spawnerAdapter struct{ d *Daemon }

func (a spawnerAdapter) Spawn(ctx context.Context, r hook.SpawnRequest) (hook.SpawnResult, error) {
	if r.Tree == nil && (r.Fan.Group != "" || r.Fan.Many()) { // one session, in a group
		all, err := a.d.fanOut(ctx, r)
		if err != nil {
			return hook.SpawnResult{}, err
		}
		return all.Items[0].Res, all.Items[0].Err
	}
	if r.Tree == nil {
		if r.Alias == "" {
			r.Alias = hook.DefaultAlias(a.d.cfg.Machine, r.Kind)
		}
		t, done, err := a.d.admit(ctx, r.Parent, r.Alias, r.AllowSpawn, false, true)
		if err != nil {
			return hook.SpawnResult{}, err
		}
		r.Tree = &t
		res, err := a.Spawn(ctx, r)
		done(err == nil)
		return res, err
	}
	if r.Kind == hook.KindRemote {
		return a.d.spawnRemote(ctx, r)
	}
	if r.Kind != hook.KindLocal {
		return hook.SpawnResult{}, &codedErr{"bad_request", "unknown subagent type"}
	}
	cwd := r.Cwd // PRD-12 P12-R3: default is the foreground session's cwd
	if cwd == "" {
		cwd = r.CallerCwd
	}
	if st, err := os.Stat(cwd); cwd != "" && (err != nil || !st.IsDir()) {
		cwd = "" // the caller's directory is gone or unreadable here
	}
	if cwd == "" && r.Repo == "" {
		var err error
		if cwd, err = a.d.ownDir(r.Alias); err != nil {
			return hook.SpawnResult{}, err
		}
	}
	var repo *handed
	if r.Repo != "" {
		var err error
		if repo, err = a.d.handoff(ctx, a.d.cfg.Machine, r.Repo, r.Alias, r.Untracked); err != nil {
			return hook.SpawnResult{}, handoffErr(err)
		}
		cwd = repo.Cwd
	}
	// PRD-18: every spawn gets a trace ID and is counted on the machine that runs it.
	trace := obs.NewTraceID()
	done := obs.SpawnStarted(string(entity.LabelLocal))
	a.d.tracer.Emit(obs.Event{Name: obs.SpanSpawnStart, TraceID: trace, Bytes: len(r.Task)})
	res, err := a.d.Spawner.Spawn(ctx, spawn.Request{
		Label: entity.LabelLocal, Alias: r.Alias, Prompt: r.Task,
		Model: r.Model, Mode: r.Mode, Agent: r.Agent, With: r.With, Cwd: cwd,
		Parent: r.Parent, Wait: r.Wait, Tree: *r.Tree, Worktree: r.Worktree, Policy: r.Policy,
	})
	if err != nil {
		if repo != nil {
			repo.discard()
		}
		code := string(spawn.CodeOf(err))
		if code == "" {
			code = string(spawn.CodeSpawnFailed)
		}
		done(code)
		a.d.tracer.Emit(obs.Event{Name: obs.SpanSpawnDone, TraceID: trace, Result: code})
		return hook.SpawnResult{}, &codedErr{string(spawn.CodeOf(err)), err.Error()}
	}
	done("")
	a.d.tracer.Emit(obs.Event{Name: obs.SpanSpawnDone, TraceID: trace, Entity: string(res.ID), Result: "ok", Root: treeRoot(*r.Tree, res.ID), Depth: treeDepth(*r.Tree)})
	out := hook.SpawnResult{
		Label: res.Label, Machine: a.d.cfg.Machine, Alias: res.Alias, ID: res.ID,
		Model: res.Model, Agent: res.Agent, FirstReply: res.FirstReply, Status: entity.StatusIdle,
		With: res.With, WillTell: a.d.watchSpawn(res.ID, r.Parent, r.Notify, res.FirstReply != ""), Branch: res.Branch,
	}
	if res.Branch != "" {
		out.Cwd = res.Cwd
	}
	if e, ok := a.d.Registry.Get(res.ID); ok {
		a.d.Peers.Ensure(*e) // the reply names the socket: it must exist before the model reads it
		out.Peer, out.AliasPeer = a.d.Peers.SocketFor(*e), a.d.Peers.AliasSocket(e.Alias)
		out.Status = e.Status
	}
	if res.ReplyError {
		out.Note = "the session's first turn ended with an API error, not an answer"
	}
	repo.describe(&out)
	return out, nil
}

// ownDir makes and trusts the work dir of a session that has no directory, as for a session of another machine
// (rpc.Server): one that nobody has trusted is refused by Claude Code, and sessions started together would share it.
func (d *Daemon) ownDir(alias string) (string, error) {
	dir := filepath.Join(d.cfg.WorkDir, alias)
	_, had := os.Lstat(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", &codedErr{"internal", "creating the work dir: " + err.Error()}
	}
	if errors.Is(had, os.ErrNotExist) {
		d.life.madeDir(dir, false)
	}
	return dir, d.trustNew(dir)
}

type codedErr struct{ code, msg string }

func (e *codedErr) Error() string     { return e.msg }
func (e *codedErr) ErrorCode() string { return e.code }

func claudeVersion(bin string) func() (string, error) {
	if bin == "" {
		bin = "claude"
	}
	return func() (string, error) {
		out, err := exec.Command(bin, "--version").Output()
		if err != nil {
			return "", err
		}
		return parseClaudeVersion(string(out))
	}
}

var versionRe = lazyre.New(`\d+\.\d+\.\d+`)

// parseClaudeVersion pulls the version number out of `claude --version`. Claude Code prints
// "2.1.339 (Claude Code)"; taking the first word was wrong for any build that prints a name first.
func parseClaudeVersion(out string) (string, error) {
	if v := versionRe.FindString(out); v != "" {
		return v, nil
	}
	if strings.TrimSpace(out) == "" {
		return "", errors.New("empty `claude --version`")
	}
	return "", fmt.Errorf("no version number in `claude --version` output %q", strings.TrimSpace(out))
}

// forwardHandler lets peers.New be given its handler before the router exists. It also times
// each line (rsap_router_latency_seconds) and traces lines for sessions on this machine (lines
// for other machines are traced by the mesh from ingress on).
type forwardHandler struct {
	mu  sync.RWMutex
	h   peers.Handler
	log *slog.Logger
	d   *Daemon
}

func (f *forwardHandler) set(h peers.Handler) { f.mu.Lock(); f.h = h; f.mu.Unlock() }

func (f *forwardHandler) Handle(ctx context.Context, dest string, line []byte) (out []byte) {
	f.mu.RLock()
	h := f.h
	f.mu.RUnlock()
	if h == nil {
		return nil
	}
	if bytes.Contains(line, []byte(`"op"`)) {
		var answer []byte
		if line, answer = f.d.socketOp(dest, line); line == nil {
			return answer
		} else if answer != nil {
			defer func() { out = answer }()
		}
	}
	t0 := time.Now()
	if f.d != nil && f.d.Router.Paced() {
		// The message may wait for its slot. The sender's connection is not kept open for that: it is
		// told what became of the message by a receipt, or a notice when it was dropped.
		n := len(line)
		f.d.Router.SubmitFunc(ctx, dest, line, router.Envelope{}, func(r router.Result) {
			f.d.observeResult(t0, dest, n, r.MsgID, string(r.Result))
			f.log.Debug("peer line routed", "dest", dest, "result", r.Result, "msg_id", r.MsgID, "detail", r.Detail)
		})
		return nil
	}
	res := h.Handle(ctx, dest, line)
	if f.d != nil {
		f.d.observeLine(t0, dest, line, res)
	}
	// Claude's own SendMessage treats any reply line on a peer socket as a failure: with a
	// reply written it reports "Timed out sending" (W1 e2e, Claude Code 2.1.339), and with
	// none it reports success. A session's real messaging socket never replies, so a peer
	// socket must not either. The result goes to the log; `rsap send` still returns it
	// through the admin socket.
	f.log.Debug("peer line routed", "dest", dest, "result", string(res))
	return nil
}
