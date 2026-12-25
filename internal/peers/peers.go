package peers

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// Handler receives every NDJSON line written to a peer socket and returns the bytes to
// write back on the same connection (a '\n' is appended). Returning nil or an empty slice
// writes nothing (Claude's own messaging socket does not reply either).
//
// line is only valid until Handle returns: it may point into the connection's read buffer,
// so a handler that keeps it must copy it.
//
// dest is "m1/aaaaaaaa" for an entity socket, "@all", "@machine:<name>" or "@group:<name>" for a
// well-known fan-out socket and "@rsap" for the control socket. Alias symlinks lead to
// the entity socket, so a line sent through "@builder.sock" arrives with the entity's ID
// as dest: the kernel resolves the alias, which is the point of using symlinks. The
// "@<alias>" form is accepted by routers (P03-R7) but is never produced here.
//
// Claude Code's SendMessage refuses an address with an "@" and one whose file is a symlink (2.1.358). For sessions every
// such name therefore has a second one: rsap.sock, all.sock, machine:<name>.sock, group:<name>.sock and
// alias:<alias>.sock, hard links to the socket. No entity's file name has a colon or lacks the ID at its end.
type Handler interface {
	Handle(ctx context.Context, dest string, line []byte) []byte
}

// Config configures the peer-socket layer.
type Config struct {
	// Dir holds every socket and symlink (e.g. ~/.rsap/peers). Created 0700.
	Dir string
	// Machine is this machine's name. Defaults to reg.Machine().
	Machine string
	// MirrorLocal makes entities on this machine get sockets too. The mesh
	// (PRD-03 P03-R3) leaves it false: local sessions use their own messaging socket.
	// W1 sets it true: a local session can only reach another local session with
	// SendMessage(to="uds:<path>"), and the router must see the line and rewrite
	// "from", so every local session needs a peer socket that stands for the other.
	MirrorLocal bool
	// MirrorExt also creates sockets for Role ext entities (non-RSAP senders).
	MirrorExt bool
	// Workers bounds concurrent socket creation and removal. Default 16.
	Workers int
	// MaxLine is the longest accepted NDJSON line in bytes, excluding the newline.
	// Default 1 MiB.
	MaxLine int
	// NoRaiseNoFile skips raising RLIMIT_NOFILE to at least 65,536 (P03-R8).
	NoRaiseNoFile bool
	// Logf receives diagnostics. Nil discards them.
	Logf func(format string, args ...any)
}

// ErrSocketInUse means a live process other than this one serves the socket path.
var ErrSocketInUse = errors.New("peers: socket is served by another process")

const (
	maxSunPath    = 104 // the smallest sun_path limit we support (macOS)
	retryBackoff  = 2 * time.Second
	tickInterval  = 250 * time.Millisecond
	writeDeadline = 10 * time.Second
)

// Peers owns the sockets. Create with New, then Start.
type Peers struct {
	cfg Config
	reg *registry.Registry
	h   Handler

	// beforeSync is a test hook, called by the run loop before every sync.
	beforeSync func()

	ctx    context.Context
	cancel context.CancelFunc
	runWG  sync.WaitGroup // the run loop
	connWG sync.WaitGroup // accept and connection goroutines

	syncMu      sync.Mutex // serialises sync()
	lastVersion uint64
	haveVersion bool
	failedAt    map[string]time.Time

	mu      sync.Mutex // guards socks, links, started, closed
	socks   map[string]*sock
	links   map[string]string // file name -> target file name: symlinks (@...), and hard links for SendMessage
	noHard  bool              // the directory takes no hard links to sockets: such a name gets a listener. Set by Start
	started bool
	closed  bool

	tmpSeq    atomic.Uint64
	closeOnce sync.Once
}

type sock struct {
	name string
	path string
	dest string
	ln   *net.UnixListener

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
}

// New returns an unstarted Peers.
func New(cfg Config, reg *registry.Registry, h Handler) *Peers {
	if cfg.Workers <= 0 {
		cfg.Workers = 16
	}
	if cfg.MaxLine <= 0 {
		cfg.MaxLine = 1 << 20
	}
	if cfg.Machine == "" {
		cfg.Machine = reg.Machine()
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	cfg.Dir = filepath.Clean(cfg.Dir)
	return &Peers{
		cfg:      cfg,
		reg:      reg,
		h:        h,
		failedAt: map[string]time.Time{},
		socks:    map[string]*sock{},
		links:    map[string]string{},
	}
}

var (
	entFileRe     = lazyre.New(`^[a-z0-9][a-z0-9-]{0,31}-[0-9a-f]{8}\.sock$`)
	plainFileRe   = lazyre.New(`^(?:all|rsap|(?:alias|group|machine):.+)\.sock$`)
	errAlreadyRun = errors.New("peers: already started")
)

// entityName is the socket file name for an entity ID, or "" if the ID is not valid.
func entityName(id entity.ID) string {
	m, s, ok := id.Split()
	if !ok {
		return ""
	}
	if canon, err := entity.MakeID(m, s); err != nil || canon != id {
		return ""
	}
	return checkName(id.FileSafe() + ".sock")
}

func aliasName(alias string) string {
	if entity.ValidAlias(alias) != nil {
		return ""
	}
	return checkName("@" + alias + ".sock")
}

// plainAlias is the name of an alias for SendMessage, "" for one that has none.
func plainAlias(alias string) string {
	if aliasName(alias) == "" {
		return ""
	}
	return checkName("alias:" + alias + ".sock")
}

// GroupSocket is the path that a session writes to for a group.
func (p *Peers) GroupSocket(name string) string {
	return filepath.Join(p.cfg.Dir, "group:"+name+".sock")
}

// AliasSocket is the path that a session writes to for an alias, "" when there can be none.
func (p *Peers) AliasSocket(alias string) string {
	n := plainAlias(alias)
	if path := filepath.Join(p.cfg.Dir, n); n != "" && len(path) < maxSunPath {
		return path
	}
	return ""
}

// Destination is what the file name of a socket stands for: "@all", "@group:x", "@builder", "m1/aaaaaaaa".
func Destination(file string) string {
	b := strings.TrimSuffix(file, ".sock")
	switch kind, name, ok := strings.Cut(b, ":"); {
	case strings.HasPrefix(b, "@"):
		return b
	case b == "all" || b == "rsap" || ok && (kind == "group" || kind == "machine"):
		return "@" + b
	case ok && kind == "alias":
		return "@" + name
	}
	if i := strings.LastIndex(b, "-"); i > 0 {
		return b[:i] + "/" + b[i+1:]
	}
	return b
}

func machineName(m string) string {
	if !entity.ValidMachine(m) {
		return ""
	}
	return checkName("@machine:" + m + ".sock")
}

// checkName is the last line of defence: a name that could leave Dir is rejected.
func checkName(n string) string {
	if n == "" || n == "." || n == ".." || n != filepath.Base(n) ||
		strings.ContainsAny(n, "/\\\x00") || strings.HasPrefix(n, ".tmp-") || len(n) > 255 {
		return ""
	}
	return n
}

// SocketFor returns the path of the socket that stands for e (whether or not this
// configuration creates one). It returns "" for an entity with an invalid ID.
func (p *Peers) SocketFor(e entity.Entity) string {
	n := entityName(e.ID)
	if n == "" {
		return ""
	}
	return filepath.Join(p.cfg.Dir, n)
}

// Start creates the directory, syncs every socket from the registry and then keeps them
// in step with registry.Watch until ctx ends or Close is called. The initial sync is
// finished when Start returns.
func (p *Peers) Start(ctx context.Context) error {
	p.mu.Lock()
	if p.started {
		p.mu.Unlock()
		return errAlreadyRun
	}
	p.started = true
	p.mu.Unlock()

	if !p.cfg.NoRaiseNoFile {
		raiseNoFile(65536)
	}
	if err := os.MkdirAll(p.cfg.Dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(p.cfg.Dir, 0o700); err != nil {
		return err
	}
	p.ctx, p.cancel = context.WithCancel(ctx)
	p.sweepStale()
	p.noHard = !p.hardLinks()

	// Watch before the first sync so no event falls into the gap.
	events, cancelWatch := p.reg.Watch()
	if err := p.sync(true); err != nil {
		cancelWatch()
		p.shutdown()
		return err
	}
	p.runWG.Add(1)
	go p.run(events, cancelWatch)
	return nil
}

// Ensure brings the sockets in step with the registry now, on the caller's goroutine, so that
// an entity registered a moment ago has its peer socket when Ensure returns. The watch loop does
// the same work asynchronously; without Ensure a reply that names the socket can reach a model
// before the socket exists. It reports whether e's socket is present.
func (p *Peers) Ensure(e entity.Entity) bool {
	p.mu.Lock()
	ok := p.started && !p.closed
	p.mu.Unlock()
	if !ok {
		return false
	}
	if err := p.sync(false); err != nil && !errors.Is(err, context.Canceled) {
		p.cfg.Logf("peers: ensure: %v", err)
	}
	n := entityName(e.ID)
	p.mu.Lock()
	_, has := p.socks[n]
	p.mu.Unlock()
	return has
}

// Close stops the loop, closes every listener and connection and removes the sockets and
// symlinks this Peers created. It waits for all goroutines. It is idempotent.
func (p *Peers) Close() {
	p.mu.Lock()
	started := p.started
	p.mu.Unlock()
	if started && p.cancel != nil {
		p.cancel()
		p.runWG.Wait()
	}
	p.shutdown()
}

func (p *Peers) run(events <-chan registry.Event, cancelWatch func()) {
	defer p.runWG.Done()
	defer p.shutdown()
	defer cancelWatch()
	tick := time.NewTicker(tickInterval)
	defer tick.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case _, ok := <-events:
			if !ok {
				return
			}
			// Events are only wake-ups. Whatever was dropped by a full channel is
			// picked up because every sync reads the whole Snapshot (level triggered).
			for drained := false; !drained; {
				select {
				case _, ok := <-events:
					if !ok {
						return
					}
				default:
					drained = true
				}
			}
		case <-tick.C:
		}
		if p.beforeSync != nil {
			p.beforeSync()
		}
		if err := p.sync(false); err != nil && !errors.Is(err, context.Canceled) {
			p.cfg.Logf("peers: sync: %v", err)
		}
	}
}

func (p *Peers) shutdown() {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		socks := make([]*sock, 0, len(p.socks))
		for _, s := range p.socks {
			socks = append(socks, s)
		}
		links := p.links
		p.socks = map[string]*sock{}
		p.links = map[string]string{}
		p.mu.Unlock()
		if p.cancel != nil {
			p.cancel()
		}
		p.parallel(len(socks), func(i int) { p.closeSock(socks[i]) })
		for name := range links {
			p.removeLink(name)
		}
		p.connWG.Wait()
	})
}

// desired computes the wanted state from a snapshot.
type desired struct {
	socks map[string]string // file name -> dest
	links map[string]string // file name -> target file name
}

// plain gives the socket target the name that SendMessage takes.
func (p *Peers) plain(d desired, name, target, dest string) {
	switch {
	case name == "":
	case p.noHard:
		d.socks[name] = dest
	default:
		d.links[name] = target
	}
}

func (p *Peers) desire(snap *registry.Snapshot) desired {
	d := desired{socks: map[string]string{}, links: map[string]string{}}
	d.socks["@rsap.sock"] = "@rsap"
	d.socks["@all.sock"] = "@all"
	p.plain(d, "rsap.sock", "@rsap.sock", "@rsap")
	p.plain(d, "all.sock", "@all.sock", "@all")
	for _, e := range snap.All() {
		if e.Machine == p.cfg.Machine && !p.cfg.MirrorLocal {
			continue
		}
		if e.Role == entity.RoleExt && !p.cfg.MirrorExt {
			continue
		}
		if m, _, ok := e.ID.Split(); !ok || m != e.Machine {
			continue
		}
		if _, group := e.GroupBody(); group {
			if g := registry.GroupName(e); g != "" {
				gn := checkName("@group:" + g + ".sock")
				d.socks[gn] = "@group:" + g
				p.plain(d, gn[1:], gn, "@group:"+g)
			}
			continue
		}
		name := entityName(e.ID)
		if name == "" {
			continue
		}
		d.socks[name] = string(e.ID)
		if mn := machineName(e.Machine); mn != "" {
			d.socks[mn] = "@machine:" + e.Machine
			p.plain(d, mn[1:], mn, "@machine:"+e.Machine)
		}
		if e.Alias != "" {
			if an := aliasName(e.Alias); an != "" {
				d.links[an] = name
				p.plain(d, plainAlias(e.Alias), name, string(e.ID))
			}
		}
	}
	return d
}

// sync makes the directory match the registry snapshot.
func (p *Peers) sync(initial bool) error {
	p.syncMu.Lock()
	defer p.syncMu.Unlock()
	if p.ctx.Err() != nil {
		return p.ctx.Err()
	}
	snap := p.reg.Snapshot()
	if !initial && p.haveVersion && snap.Version == p.lastVersion {
		return nil
	}
	d := p.desire(snap)

	p.mu.Lock()
	var rm []*sock
	for name, s := range p.socks {
		if dest, ok := d.socks[name]; !ok || dest != s.dest {
			rm = append(rm, s)
			delete(p.socks, name)
		}
	}
	var add []string
	for name := range d.socks {
		if _, ok := p.socks[name]; !ok {
			add = append(add, name)
		}
	}
	var rmLinks []string
	for name, target := range p.links {
		if t, ok := d.links[name]; !ok || t != target {
			if !ok {
				rmLinks = append(rmLinks, name)
				delete(p.links, name)
			}
		}
	}
	p.mu.Unlock()

	// Removals first: the 2 s bound matters more than creation speed.
	for _, name := range rmLinks {
		p.removeLink(name)
	}
	p.parallel(len(rm), func(i int) { p.closeSock(rm[i]) })

	now := time.Now()
	var fatal error
	failed := atomic.Bool{}
	var failMu sync.Mutex
	p.parallel(len(add), func(i int) {
		name := add[i]
		failMu.Lock()
		last, bad := p.failedAt[name]
		failMu.Unlock()
		if bad && now.Sub(last) < retryBackoff {
			failed.Store(true)
			return
		}
		err := p.createSock(name, d.socks[name])
		failMu.Lock()
		defer failMu.Unlock()
		if err != nil {
			p.failedAt[name] = now
			failed.Store(true)
			p.cfg.Logf("peers: create %s: %v", name, err)
			if errors.Is(err, ErrSocketInUse) {
				fatal = err
			}
			return
		}
		delete(p.failedAt, name)
	})
	for name := range p.failedAt {
		if _, ok := d.socks[name]; !ok {
			delete(p.failedAt, name)
		}
	}

	// Links lead only to a socket that exists.
	var mk [][2]string
	p.mu.Lock()
	for an, target := range d.links {
		if _, ok := p.socks[target]; !ok {
			continue
		}
		if cur, ok := p.links[an]; ok && cur == target {
			continue
		}
		mk = append(mk, [2]string{an, target})
	}
	p.mu.Unlock()
	for _, l := range mk {
		if err := p.makeLink(l[0], l[1]); err != nil {
			p.cfg.Logf("peers: name %s: %v", l[0], err)
			failed.Store(true)
			continue
		}
		p.mu.Lock()
		p.links[l[0]] = l[1]
		p.mu.Unlock()
	}

	// A failure leaves haveVersion false so the next tick retries (after the backoff).
	p.lastVersion, p.haveVersion = snap.Version, !failed.Load()
	if fatal != nil && initial {
		return fatal
	}
	return nil
}

// parallel runs fn(0..n-1) on at most cfg.Workers goroutines and waits for them.
func (p *Peers) parallel(n int, fn func(i int)) {
	if n == 0 {
		return
	}
	w := p.cfg.Workers
	if w > n {
		w = n
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(w)
	for k := 0; k < w; k++ {
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				fn(i)
			}
		}()
	}
	wg.Wait()
}

func (p *Peers) createSock(name, dest string) error {
	path := filepath.Join(p.cfg.Dir, name)
	ln, err := listenUnix(path)
	if err != nil {
		return err
	}
	s := &sock{name: name, path: path, dest: dest, ln: ln, conns: map[net.Conn]struct{}{}}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		ln.Close()
		return context.Canceled
	}
	p.socks[name] = s
	p.connWG.Add(1)
	p.mu.Unlock()
	go p.accept(s)
	return nil
}

func (p *Peers) closeSock(s *sock) {
	s.mu.Lock()
	s.closed = true
	conns := s.conns
	s.conns = map[net.Conn]struct{}{}
	s.mu.Unlock()
	s.ln.Close() // unlinks the path
	for c := range conns {
		c.Close()
	}
}

// listenUnix binds path. A stale socket file from a crashed daemon is replaced; a live
// one is ErrSocketInUse; anything that is not a socket is left alone and is an error.
func listenUnix(path string) (*net.UnixListener, error) {
	if len(path) >= maxSunPath {
		return nil, fmt.Errorf("socket path too long (%d >= %d): %s", len(path), maxSunPath, path)
	}
	addr := &net.UnixAddr{Name: path, Net: "unix"}
	for attempt := 0; ; attempt++ {
		ln, err := net.ListenUnix("unix", addr)
		if err == nil {
			// Directory is 0700, so the umask window before this chmod is harmless.
			if err := os.Chmod(path, 0o600); err != nil {
				ln.Close()
				return nil, err
			}
			return ln, nil
		}
		if attempt > 0 || !errors.Is(err, syscall.EADDRINUSE) {
			return nil, err
		}
		if err := removeIfStale(path); err != nil {
			return nil, err
		}
	}
}

func removeIfStale(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s exists and is not a socket", path)
	}
	c, err := net.DialTimeout("unix", path, 500*time.Millisecond)
	if err == nil {
		c.Close()
		return fmt.Errorf("%w: %s", ErrSocketInUse, path)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, syscall.ENOENT) {
		return fmt.Errorf("%w: %s (%v)", ErrSocketInUse, path, err)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// sweepStale removes what a crashed daemon left: our links and dead sockets
// with names this package would create. Live sockets and other files are not touched.
func (p *Peers) sweepStale() {
	ents, err := os.ReadDir(p.cfg.Dir)
	if err != nil {
		return
	}
	for _, de := range ents {
		name := de.Name()
		path := filepath.Join(p.cfg.Dir, name)
		switch {
		case strings.HasPrefix(name, ".tmp-"):
			if fi, err := os.Lstat(path); err != nil {
				continue
			} else if fi.Mode()&os.ModeSymlink != 0 {
				os.Remove(path)
			} else if fi.Mode()&os.ModeSocket != 0 {
				_ = removeIfStale(path)
			}
		case strings.HasPrefix(name, "@") && strings.HasSuffix(name, ".sock"):
			fi, err := os.Lstat(path)
			if err != nil {
				continue
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				os.Remove(path)
			} else if fi.Mode()&os.ModeSocket != 0 {
				_ = removeIfStale(path)
			}
		case entFileRe.MatchString(name), plainFileRe.MatchString(name):
			if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
				_ = removeIfStale(path)
			}
		}
	}
}

// makeLink atomically points <Dir>/<name> at the sibling <target>: a symlink for a name with "@", else a hard link. The
// target is a bare file name, so it can only ever resolve inside Dir.
func (p *Peers) makeLink(name, target string) error {
	if checkName(name) == "" || checkName(target) == "" {
		return fmt.Errorf("refusing unsafe link %q -> %q", name, target)
	}
	tmp := filepath.Join(p.cfg.Dir, fmt.Sprintf(".tmp-%d-%d", os.Getpid(), p.tmpSeq.Add(1)))
	var err error
	if strings.HasPrefix(name, "@") {
		err = os.Symlink(target, tmp)
	} else {
		err = os.Link(filepath.Join(p.cfg.Dir, target), tmp)
	}
	if err != nil {
		return err
	}
	err = os.Rename(tmp, filepath.Join(p.cfg.Dir, name))
	os.Remove(tmp) // it is still there after an error, and when both names were the same file already
	return err
}

// hardLinks reports whether a hard link to a socket works here: not every file system has them.
func (p *Peers) hardLinks() bool {
	a := filepath.Join(p.cfg.Dir, fmt.Sprintf(".tmp-%d-%d", os.Getpid(), p.tmpSeq.Add(1)))
	ln, err := listenUnix(a)
	if err != nil {
		return true // nothing to go by; the names themselves will say why they fail
	}
	defer ln.Close()
	b := a + "b"
	if err := os.Link(a, b); err != nil {
		p.cfg.Logf("peers: no hard links to sockets in %s (%v): using more listeners", p.cfg.Dir, err)
		return false
	}
	defer os.Remove(b)
	c, err := net.DialTimeout("unix", b, time.Second)
	if err != nil {
		p.cfg.Logf("peers: a hard link to a socket in %s does not answer (%v): using more listeners", p.cfg.Dir, err)
		return false
	}
	c.Close()
	return true
}

// removeLink removes a name that makeLink made.
func (p *Peers) removeLink(name string) {
	path := filepath.Join(p.cfg.Dir, name)
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&(os.ModeSymlink|os.ModeSocket) != 0 {
		os.Remove(path)
	}
}

func (p *Peers) accept(s *sock) {
	defer p.connWG.Done()
	for {
		c, err := s.ln.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			select { // EMFILE and friends: back off, do not spin
			case <-p.ctx.Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
			continue
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			c.Close()
			return
		}
		s.conns[c] = struct{}{}
		p.connWG.Add(1)
		s.mu.Unlock()
		go p.serve(s, c)
	}
}

var readerPool = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, 4096) }}

type tooLongError struct{}

func (tooLongError) Error() string { return "line too long" }

// readLine reads one line without its newline, refusing more than max bytes.
func readLine(br *bufio.Reader, max int) ([]byte, error) {
	var acc []byte
	for {
		frag, err := br.ReadSlice('\n')
		body := frag
		if n := len(body); n > 0 && body[n-1] == '\n' {
			body = body[:n-1]
		}
		if len(acc)+len(body) > max {
			return nil, tooLongError{}
		}
		if acc == nil && err == nil {
			// The whole line is in the buffer: the handler gets it without a copy. It
			// must not keep the slice past its return (the router does not: it rewrites
			// into a new buffer), because the next read reuses the buffer.
			return trimCR(body), nil
		}
		acc = append(acc, body...)
		switch {
		case err == nil:
			return trimCR(acc), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return trimCR(acc), err
		}
	}
}

func trimCR(b []byte) []byte {
	if n := len(b); n > 0 && b[n-1] == '\r' {
		return b[:n-1]
	}
	return b
}

func (p *Peers) serve(s *sock, c net.Conn) {
	defer p.connWG.Done()
	defer func() {
		c.Close()
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
	}()
	// The handler returns before the connection does, so p.ctx (ends with Close) is the
	// only cancellation it needs: no per-connection context, no cancel registration.
	ctx := p.ctx
	br := readerPool.Get().(*bufio.Reader)
	br.Reset(c)
	defer func() {
		br.Reset(nil) // do not keep the connection alive through the pool
		readerPool.Put(br)
	}()
	for {
		line, err := readLine(br, p.cfg.MaxLine)
		var tl tooLongError
		if errors.As(err, &tl) {
			// Log and close: a peer socket never writes a line of its own (Claude Code's SendMessage
			// would read it as a reply and report a timeout; threat review S-15).
			p.cfg.Logf("peer socket %s: line longer than %d bytes, connection closed", s.dest, p.cfg.MaxLine)
			return
		}
		if len(line) > 0 {
			if reply := p.call(ctx, s.dest, line); len(reply) > 0 {
				if !p.write(c, reply) {
					return
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *Peers) write(c net.Conn, b []byte) bool {
	out := make([]byte, 0, len(b)+1)
	out = append(append(out, b...), '\n')
	c.SetWriteDeadline(time.Now().Add(writeDeadline))
	_, err := c.Write(out)
	return err == nil
}

// call runs the handler, turning a panic into an error line.
func (p *Peers) call(ctx context.Context, dest string, line []byte) (reply []byte) {
	defer func() {
		if r := recover(); r != nil {
			reply, _ = json.Marshal(map[string]any{"ok": false, "error": "internal", "detail": fmt.Sprint(r)})
		}
	}()
	return p.h.Handle(ctx, dest, line)
}
