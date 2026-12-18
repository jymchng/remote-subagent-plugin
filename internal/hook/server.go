package hook

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/obs"
)

// Defaults (PRD-14 P14-R1..R3, R11, R12).
const (
	DefaultPort         = 47318
	DefaultMaxInflight  = 256
	DefaultHookTimeout  = 1800 * time.Second // the `timeout` in hooks.json for PreToolUse
	maxBody             = 4 << 20
	minTokenLen         = 32
	headerDisable       = "X-Rsap-Disable"
	PathPreToolUse      = "/v2/hook/pretooluse"
	PathHealthz         = "/v2/healthz"
	emptyAnswer         = "{}"
	contentTypeJSONUTF8 = "application/json"
)

// ErrTokenPerm means the token file is readable by group or others.
var ErrTokenPerm = errors.New("hook: token file must not be readable by group or others (want mode 0600)")

// LoadToken reads the bearer token from path. It refuses a file that is not a regular file,
// that group or others can access, or whose token is shorter than 32 characters.
func LoadToken(path string) ([]byte, error) {
	// O_NOFOLLOW: a symlink at the token path is refused, not followed to a file whose mode
	// is then checked (threat review S-6).
	f, err := os.OpenFile(path, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("hook: token path %s is not a regular file", path)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%w: %s has mode %04o", ErrTokenPerm, path, st.Mode().Perm())
	}
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return nil, err
	}
	tok := []byte(strings.TrimSpace(string(b)))
	if len(tok) < minTokenLen {
		return nil, fmt.Errorf("hook: token in %s is shorter than %d characters", path, minTokenLen)
	}
	return tok, nil
}

// EnsureToken creates a random 256-bit token file (mode 0600) when path does not exist and
// returns the token either way.
func EnsureToken(path string) ([]byte, error) {
	if tok, err := LoadToken(path); err == nil {
		return tok, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	tok := hex.EncodeToString(raw[:])
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return LoadToken(path)
		}
		return nil, err
	}
	if _, err := f.WriteString(tok + "\n"); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return []byte(tok), nil
}

// Server serves PreToolUse over HTTP on loopback. SessionStart is not served here: Claude
// Code ignores http SessionStart hooks (P14-R2a), so it goes through Handler.Dispatch over
// the admin socket.
type Server struct {
	Handler *Handler
	Token   []byte // required

	// Health answers GET /v2/healthz (PRD-18 P18-R8): ok false is a 503, and body is the JSON
	// of the component states. nil: always 200 {"ok":true}.
	Health func() (ok bool, body []byte)

	MaxInflight int           // 0 = DefaultMaxInflight
	HookTimeout time.Duration // 0 = DefaultHookTimeout; bounds a matching call and its write deadline
	// Connection timeouts for the fast path. A matching call lifts the read and write
	// deadlines for its own connection, so these never cut a spawn short.
	ReadHeaderTimeout time.Duration // 0 = 5s
	ReadTimeout       time.Duration // 0 = 30s
	WriteTimeout      time.Duration // 0 = 10s
	IdleTimeout       time.Duration // 0 = 120s

	sem   chan struct{}
	hosts map[string]bool

	mu     sync.Mutex // guards srv and closed: Serve and Shutdown run on different goroutines
	srv    *http.Server
	closed bool // Shutdown or Close ran; a Serve that starts later must not start serving
}

// ListenLoopback listens on a loopback TCP address. Anything that is not a loopback IP
// literal ("127.0.0.1:port", "[::1]:port") is refused: hooks must never be reachable from
// the network (P14-R3). "localhost" is not accepted because it may resolve elsewhere.
func ListenLoopback(addr string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("hook: %q is not a loopback IP address", addr)
	}
	return net.Listen("tcp", addr)
}

// Serve serves on ln until Shutdown. ln must be loopback. It returns http.ErrServerClosed
// after a clean Shutdown.
func (s *Server) Serve(ln net.Listener) error {
	if len(s.Token) < minTokenLen {
		return errors.New("hook: Server.Token is missing or too short")
	}
	if s.Handler == nil {
		return errors.New("hook: Server.Handler is nil")
	}
	ta, ok := ln.Addr().(*net.TCPAddr)
	if !ok || !ta.IP.IsLoopback() {
		return fmt.Errorf("hook: listener %s is not a loopback TCP address", ln.Addr())
	}
	port := fmt.Sprint(ta.Port)
	s.hosts = map[string]bool{"127.0.0.1:" + port: true, "localhost:" + port: true}
	n := s.MaxInflight
	if n <= 0 {
		n = DefaultMaxInflight
	}
	s.sem = make(chan struct{}, n)
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&s.HookTimeout, DefaultHookTimeout)
	def(&s.ReadHeaderTimeout, 5*time.Second)
	def(&s.ReadTimeout, 30*time.Second)
	def(&s.WriteTimeout, 10*time.Second)
	def(&s.IdleTimeout, 120*time.Second)

	// Two exact paths: a switch is cheaper than a ServeMux, which also cleans the path and
	// matches patterns. An unknown path is a 404 after the Host and bearer checks, as before.
	routes := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case PathPreToolUse:
			s.preToolUse(w, r)
		case PathHealthz:
			s.healthz(w, r)
		default:
			writeText(w, http.StatusNotFound, `{"error":"not_found"}`)
		}
	})
	srv := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.guard(routes, w, r) }),
		ReadHeaderTimeout: s.ReadHeaderTimeout,
		ReadTimeout:       s.ReadTimeout,
		WriteTimeout:      s.WriteTimeout,
		IdleTimeout:       s.IdleTimeout,
		MaxHeaderBytes:    16 << 10,
	}
	s.mu.Lock()
	if s.closed {
		// Shutdown beat us here (for example `rsap down` right after `rsap up`): do not
		// start serving a listener nobody will ever close.
		s.mu.Unlock()
		ln.Close()
		return http.ErrServerClosed
	}
	s.srv = srv
	s.mu.Unlock()
	return srv.Serve(ln)
}

// Shutdown stops accepting and waits for in-flight calls until ctx ends.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	srv := s.srv
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}

// Close drops every connection at once.
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	srv := s.srv
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Close()
}

func writeText(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", contentTypeJSONUTF8)
	w.WriteHeader(code)
	io.WriteString(w, body)
}

// guard enforces the Host and bearer checks on every route (P14-R3).
func (s *Server) guard(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if !s.hosts[strings.ToLower(r.Host)] {
		writeText(w, http.StatusMisdirectedRequest, `{"error":"misdirected_request"}`)
		return
	}
	const prefix = "Bearer "
	got := r.Header.Get("Authorization")
	ok := len(got) > len(prefix) && strings.EqualFold(got[:len(prefix)], prefix) &&
		subtle.ConstantTimeCompare([]byte(got[len(prefix):]), s.Token) == 1
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="rsap"`)
		writeText(w, http.StatusUnauthorized, `{"error":"unauthorized"}`)
		return
	}
	next.ServeHTTP(w, r)
}

// readBody reads the request body (at most maxBody) into a buffer of the right size when the
// client said how long it is.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if n := r.ContentLength; n > 0 && n <= maxBody {
		buf := make([]byte, n)
		if _, err := io.ReadFull(r.Body, buf); err != nil {
			return nil, err
		}
		return buf, nil
	}
	return io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
}

// mayMatch is a cheap necessary condition for Matches: MatchType accepts only a
// subagent_type whose last ":" segment is local, remote, localclaudesession,
// remoteclaudesession or remotesession (any case, surrounding space ignored), so each
// contains "local" or "remote". A body with a backslash might spell those with JSON
// escapes and always takes the full decode. A body without either word, in any case, cannot
// match. False positives (a prompt that says "local") only cost the decode.
func mayMatch(b []byte) bool {
	if bytes.IndexByte(b, '\\') >= 0 {
		return true
	}
	for i := 0; i+4 < len(b); i++ {
		switch b[i] | 0x20 {
		case 'l':
			if b[i+1]|0x20 == 'o' && b[i+2]|0x20 == 'c' && b[i+3]|0x20 == 'a' && b[i+4]|0x20 == 'l' {
				return true
			}
		case 'r':
			if i+5 < len(b) && b[i+1]|0x20 == 'e' && b[i+2]|0x20 == 'm' && b[i+3]|0x20 == 'o' && b[i+4]|0x20 == 't' && b[i+5]|0x20 == 'e' {
				return true
			}
		}
	}
	return false
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeText(w, http.StatusMethodNotAllowed, `{"error":"method_not_allowed"}`)
		return
	}
	if s.Health == nil {
		writeText(w, http.StatusOK, `{"ok":true}`)
		return
	}
	ok, body := s.Health()
	code := http.StatusOK
	if !ok {
		code = http.StatusServiceUnavailable // P18-R8: a component the daemon cannot work without is down
	}
	writeText(w, code, string(body))
}

func (s *Server) preToolUse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeText(w, http.StatusMethodNotAllowed, `{"error":"method_not_allowed"}`)
		return
	}
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	default:
		w.Header().Set("Retry-After", "1")
		writeText(w, http.StatusServiceUnavailable, `{"error":"too_many_inflight_hooks"}`)
		return
	}
	body, err := readBody(w, r)
	if err != nil {
		writeText(w, http.StatusBadRequest, `{"error":"bad_request"}`)
		return
	}
	if !mayMatch(body) && json.Valid(body) {
		// Nothing in the body can name one of our subagent types, so the decoded payload
		// would only be thrown away: Matches is false for it whatever else it holds. (A body
		// that is not JSON still gets the 400 from the decode below.)
		obs.HookRequests.With("pretooluse", decPass).Inc()
		writeText(w, http.StatusOK, emptyAnswer)
		return
	}
	p, err := DecodePayload(body)
	if err != nil {
		writeText(w, http.StatusBadRequest, `{"error":"bad_json"}`)
		return
	}
	if strings.TrimSpace(r.Header.Get(headerDisable)) == "1" {
		p.Disabled = true
	}
	ctx := r.Context()
	if Matches(p) && !p.Disabled {
		// This call holds the connection for the whole spawn. Lift the deadlines for this
		// connection; the server-wide ones stay short for everything else. The read deadline
		// matters too: when it fires, net/http's background read cancels the request context.
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Time{})
		_ = rc.SetWriteDeadline(time.Now().Add(s.HookTimeout + 30*time.Second))
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.HookTimeout)
		defer cancel()
	}
	out := s.Handler.PreToolUse(ctx, p)
	if out == "" {
		out = emptyAnswer
	}
	writeText(w, http.StatusOK, out)
}
