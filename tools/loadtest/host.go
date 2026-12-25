package main

// The session host: one process per machine that plays every Claude Code session of that
// machine. Discovery (internal/discover) recognises a session by ~/.claude/sessions/<pid>.json,
// a live pid whose /proc/<pid>/stat start time matches, an executable named claude, and a
// messaging socket that accepts a connection. One process per session would cost thousands of
// processes, so each session is an OS thread of this process (runtime.LockOSThread): Linux gives
// every thread its own id, /proc/<tid>/stat answers for it, and its exe is this binary, which
// the orchestrator runs under the name "claude". Each session listens on its own unix socket
// and counts the cross-session lines that arrive, with their one-way latency (the sender put
// its send time in the text; every process runs on the same host clock).

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type hostConfig struct {
	Machine    string
	Index      int // machine index, the first two hex digits of every session id
	Sessions   int
	First      int
	ClaudeHome string
	SockDir    string
	Ctl        string // control socket
	Admin      string // the daemon's admin socket
}

type session struct {
	short, uuid string
	tid         int
	sock        string
	ln          net.Listener
	quit        chan struct{}
}

type host struct {
	cfg hostConfig

	mu       sync.Mutex
	sessions []*session
	next     int
	spawned  int

	recv    atomic.Int64
	lat     *histogram
	bad     atomic.Int64
	sendErr atomic.Int64
	sent    atomic.Int64

	targets atomic.Pointer[[]target]
	pool    sync.Map // peer socket path -> *connPool
}

type target struct{ ID, Addr string }

func runHost(args []string) error {
	var c hostConfig
	fs := newFlags("host")
	fs.StringVar(&c.Machine, "machine", "", "machine name")
	fs.IntVar(&c.Index, "index", 0, "machine index")
	fs.IntVar(&c.Sessions, "sessions", 10, "sessions to start")
	fs.IntVar(&c.First, "first", 0, "number of this host's first session (ids stay unique per machine)")
	fs.StringVar(&c.ClaudeHome, "claude-home", "", "the machine's ~/.claude")
	fs.StringVar(&c.SockDir, "sock-dir", "", "directory for messaging sockets")
	fs.StringVar(&c.Ctl, "ctl", "", "control socket")
	fs.StringVar(&c.Admin, "admin", "", "daemon admin socket")
	if err := fs.Parse(args); err != nil {
		return err
	}
	debug.SetMaxThreads(100000)
	h := &host{cfg: c, lat: newHistogram(), next: c.First}
	if err := os.MkdirAll(filepath.Join(c.ClaudeHome, "sessions"), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(c.SockDir, 0o700); err != nil {
		return err
	}
	_ = os.Remove(c.Ctl)
	ln, err := net.Listen("unix", c.Ctl)
	if err != nil {
		return err
	}
	// Sessions start in parallel; the orchestrator polls "stats" until all are up.
	errc := make(chan error, 1)
	go func() {
		var wg sync.WaitGroup
		next := make(chan int)
		for w := 0; w < 32; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range next {
					if _, err := h.newSession(false); err != nil {
						select {
						case errc <- fmt.Errorf("session %d: %w", i, err):
						default:
						}
					}
				}
			}()
		}
		for i := 0; i < c.Sessions; i++ {
			next <- i
		}
		close(next)
		wg.Wait()
	}()
	go func() {
		if err := <-errc; err != nil {
			fmt.Fprintln(os.Stderr, "session host:", err)
			os.Exit(1)
		}
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go h.serveCtl(conn)
	}
}

// newSession starts one session thread and writes its session file. Safe for concurrent use.
// spawnBase starts the ids of spawned sessions, above any host's static range (only the first
// host of a machine takes spawns).
const spawnBase = 0x800000

func (h *host) newSession(spawned bool) (*session, error) {
	h.mu.Lock()
	var k int
	if spawned {
		k = spawnBase + h.spawned
		h.spawned++
	} else {
		k = h.next
		h.next++
	}
	h.mu.Unlock()
	short := fmt.Sprintf("%02x%06x", h.cfg.Index&0xff, k)
	s := &session{
		short: short,
		uuid:  fmt.Sprintf("%s-0000-4000-8000-%012x", short, k),
		sock:  filepath.Join(h.cfg.SockDir, short+".sock"),
		quit:  make(chan struct{}),
	}
	_ = os.Remove(s.sock)
	ln, err := net.Listen("unix", s.sock)
	if err != nil {
		return nil, err
	}
	s.ln = ln
	tidc := make(chan int)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
		tidc <- gettid()
		<-s.quit
	}()
	s.tid = <-tidc
	ticks, err := threadStart(s.tid)
	if err != nil {
		return nil, err
	}
	go h.accept(s)
	sf := map[string]any{
		"pid": s.tid, "sessionId": s.uuid, "cwd": h.cfg.SockDir, "startedAt": time.Now().UnixMilli(),
		"procStart": strconv.FormatUint(ticks, 10), "kind": "interactive",
		"messagingSocketPath": s.sock, "name": "lt-" + short, "status": "idle", "version": "2.1.339",
	}
	b, _ := json.Marshal(sf)
	p := filepath.Join(h.cfg.ClaudeHome, "sessions", strconv.Itoa(s.tid)+".json")
	if err := os.WriteFile(p+".tmp", b, 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.sessions = append(h.sessions, s)
	h.mu.Unlock()
	return s, nil
}

// threadStart is field 22 of /proc/<tid>/stat, as discovery reads it.
func threadStart(tid int) (uint64, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", tid))
	if err != nil {
		return 0, err
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	f := strings.Fields(s[i+1:])
	if len(f) < 20 {
		return 0, errors.New("short stat")
	}
	return strconv.ParseUint(f[19], 10, 64)
}

func (h *host) accept(s *session) {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go h.read(c)
	}
}

// read counts the lines arriving on a messaging socket. A real session never answers on it.
func (h *host) read(c net.Conn) {
	defer c.Close()
	br := bufio.NewReaderSize(c, 64<<10)
	for {
		line, err := br.ReadSlice('\n')
		if len(line) > 0 {
			h.got(line)
		}
		if err == bufio.ErrBufferFull {
			for err == bufio.ErrBufferFull {
				_, err = br.ReadSlice('\n')
			}
		}
		if err != nil {
			return
		}
	}
}

// got parses the "LT|<unix nanos>|" marker the sender put in the text.
func (h *host) got(line []byte) {
	now := time.Now().UnixNano()
	i := strings.Index(string(line), "LT|")
	if i < 0 {
		h.bad.Add(1)
		return
	}
	rest := string(line[i+3:])
	j := strings.IndexByte(rest, '|')
	if j < 0 {
		h.bad.Add(1)
		return
	}
	sent, err := strconv.ParseInt(rest[:j], 10, 64)
	if err != nil {
		h.bad.Add(1)
		return
	}
	h.recv.Add(1)
	h.lat.add(time.Duration(now - sent))
}

// --- control -------------------------------------------------------------------------------

type ctlReq struct {
	Op      string  `json:"op"`
	Rate    float64 `json:"rate"`    // messages/s from this host
	Seconds float64 `json:"seconds"` // load duration
	Conns   int     `json:"conns"`   // concurrent writers
	Target  string  `json:"target"`  // "" = random among Targets, else one entity ID (fan-in)
	Remote  bool    `json:"remote"`  // only targets on other machines
	Reset   bool    `json:"reset"`
}

type ctlResp struct {
	Short    string    `json:"short,omitempty"`
	UUID     string    `json:"uuid,omitempty"`
	Targets  int       `json:"targets,omitempty"`
	Sent     int64     `json:"sent"`
	SendErr  int64     `json:"send_errors"`
	Recv     int64     `json:"recv"`
	Bad      int64     `json:"bad"`
	Lat      histSnap  `json:"latency"`
	Sessions int       `json:"sessions"`
	Error    string    `json:"error,omitempty"`
	At       time.Time `json:"at"`
}

func (h *host) serveCtl(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	enc := json.NewEncoder(c)
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		var r ctlReq
		if err := json.Unmarshal(line, &r); err != nil {
			enc.Encode(ctlResp{Error: err.Error()})
			continue
		}
		enc.Encode(h.do(r))
	}
}

func (h *host) do(r ctlReq) ctlResp {
	switch r.Op {
	case "spawn": // from the stub `claude --bg`
		s, err := h.newSession(true)
		if err != nil {
			return ctlResp{Error: err.Error()}
		}
		return ctlResp{Short: s.short, UUID: s.uuid}
	case "targets": // refresh the destination list from the daemon
		n, err := h.refreshTargets(r.Remote)
		if err != nil {
			return ctlResp{Error: err.Error()}
		}
		return ctlResp{Targets: n}
	case "load":
		h.load(r)
		return h.stats(false)
	case "stats":
		return h.stats(r.Reset)
	}
	return ctlResp{Error: "unknown op"}
}

func (h *host) stats(reset bool) ctlResp {
	h.mu.Lock()
	n := len(h.sessions)
	h.mu.Unlock()
	r := ctlResp{Sent: h.sent.Load(), SendErr: h.sendErr.Load(), Recv: h.recv.Load(), Bad: h.bad.Load(), Lat: h.lat.snap(), Sessions: n, At: time.Now()}
	if reset {
		h.sent.Store(0)
		h.sendErr.Store(0)
		h.recv.Store(0)
		h.bad.Store(0)
		h.lat.reset()
	}
	return r
}

type listed struct {
	Entities []struct {
		ID      string `json:"id"`
		Address string `json:"address"`
	} `json:"entities"`
}

func adminCall(path string, req any, resp any) error {
	c, err := net.DialTimeout("unix", path, 5*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(120 * time.Second))
	b, _ := json.Marshal(req)
	if _, err := c.Write(append(b, '\n')); err != nil {
		return err
	}
	return json.NewDecoder(bufio.NewReaderSize(c, 1<<20)).Decode(resp)
}

func (h *host) refreshTargets(remoteOnly bool) (int, error) {
	var l listed
	if err := adminCall(h.cfg.Admin, map[string]string{"op": "ls"}, &l); err != nil {
		return 0, err
	}
	var ts []target
	for _, e := range l.Entities {
		if !strings.Contains(e.ID, "/") || !strings.HasPrefix(e.Address, "uds:") {
			continue
		}
		if remoteOnly && strings.HasPrefix(e.ID, h.cfg.Machine+"/") {
			continue
		}
		ts = append(ts, target{ID: e.ID, Addr: strings.TrimPrefix(e.Address, "uds:")})
	}
	h.targets.Store(&ts)
	h.dropConns()
	return len(ts), nil
}

// dropConns closes the idle connections of the load before this one: the daemon behind them may have been restarted
// since (churn, startup), and each would count as a send error of a load that has none.
func (h *host) dropConns() {
	h.pool.Range(func(_, v any) bool {
		for p := v.(*connPool); ; {
			select {
			case c := <-p.c:
				c.Close()
				continue
			default:
			}
			return true
		}
	})
}

// connPool keeps a few connections to one peer socket. Each line costs the daemon a spool
// append before it reads the next one from that connection, so a destination needs several.
type connPool struct{ c chan net.Conn }

const perTargetConns = 8

func (h *host) conn(path string) (net.Conn, *connPool, error) {
	v, _ := h.pool.LoadOrStore(path, &connPool{c: make(chan net.Conn, perTargetConns)})
	p := v.(*connPool)
	select {
	case c := <-p.c:
		return c, p, nil
	default:
	}
	c, err := net.DialTimeout("unix", path, 5*time.Second)
	return c, p, err
}

func (p *connPool) put(c net.Conn) {
	select {
	case p.c <- c:
	default:
		c.Close()
	}
}

// load sends r.Rate messages/s for r.Seconds from random local sessions to random targets
// (or to r.Target), open loop: a writer that falls behind does not slow the schedule.
func (h *host) load(r ctlReq) {
	tsp := h.targets.Load()
	h.mu.Lock()
	senders := append([]*session(nil), h.sessions...)
	h.mu.Unlock()
	if tsp == nil || len(*tsp) == 0 || len(senders) == 0 || r.Rate <= 0 {
		return
	}
	ts := *tsp
	var fixed *target
	if r.Target != "" {
		for i := range ts {
			if ts[i].ID == r.Target {
				fixed = &ts[i]
			}
		}
		if fixed == nil {
			h.sendErr.Add(1)
			return
		}
	}
	conns := r.Conns
	if conns <= 0 {
		conns = 64
	}
	total := int64(r.Rate * r.Seconds)
	tokens := make(chan int64, conns*4)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(r.Seconds*float64(time.Second))+30*time.Second)
	defer cancel()
	go func() {
		defer close(tokens)
		start := time.Now()
		for i := int64(0); i < total; i++ {
			due := start.Add(time.Duration(float64(i) / r.Rate * float64(time.Second)))
			if d := time.Until(due); d > 0 {
				time.Sleep(d)
			}
			select {
			case tokens <- i:
			case <-ctx.Done():
				return
			}
		}
	}()
	var wg sync.WaitGroup
	for w := 0; w < conns; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range tokens {
				t := fixed
				if t == nil {
					t = &ts[rand.IntN(len(ts))]
				}
				s := senders[rand.IntN(len(senders))]
				if err := h.sendOne(s, t, i); err != nil {
					h.sendErr.Add(1)
				} else {
					h.sent.Add(1)
				}
			}
		}()
	}
	wg.Wait()
}

func (h *host) sendOne(s *session, t *target, seq int64) error {
	c, p, err := h.conn(t.Addr)
	if err != nil {
		return err
	}
	from := "uds:" + s.sock
	text := fmt.Sprintf("LT|%d|%s|%d", time.Now().UnixNano(), s.short, seq)
	body := fmt.Sprintf(`{"msgV":1,"type":"user","priority":"next","from":%q,"message":{"role":"user","content":%q}}`,
		from, `<cross-session-message from="`+from+`" from-name="lt-`+s.short+`">`+text+`</cross-session-message>`)
	c.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if _, err := c.Write(append([]byte(body), '\n')); err != nil {
		c.Close()
		return err
	}
	p.put(c)
	return nil
}
