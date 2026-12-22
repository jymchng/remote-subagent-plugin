package spawn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// agentsFallbackAfter is how long id resolution relies on the session files alone before
// it also asks `claude agents` (which takes seconds on a busy machine).
const agentsFallbackAfter = 300 * time.Millisecond

var (
	backgroundedRe = lazyre.New(`backgrounded\s*\x{00B7}\s*([0-9a-f]{8})`)
	copyRe         = lazyre.New(`started a copy[^0-9a-f]*([0-9a-f]{6,})`)
	versionRe      = lazyre.New(`(\d+)\.(\d+)\.(\d+)`)
)

// parseBackgrounded extracts the 8-hex id from "backgrounded · <id>" (middle dot U+00B7).
func parseBackgrounded(out string) string {
	m := backgroundedRe.FindStringSubmatch(out)
	if m == nil {
		return ""
	}
	return m[1]
}

// buildEnv is base minus the variables that would make the child think it runs inside a
// Claude session, overridden by extra, plus RSAP_DISABLE=1 (no onward proxying, D24).
func buildEnv(base, extra []string) []string {
	drop := map[string]bool{"CLAUDECODE": true, "CLAUDE_CODE_ENTRYPOINT": true,
		"CLAUDE_CODE_SESSION_ID": true, "RSAP_DISABLE": true}
	over := map[string]bool{}
	for _, kv := range extra {
		if k, _, ok := strings.Cut(kv, "="); ok {
			over[k] = true
		}
	}
	out := make([]string, 0, len(base)+len(extra)+1)
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] && !over[k] {
			out = append(out, kv)
		}
	}
	for _, kv := range extra {
		if k, _, _ := strings.Cut(kv, "="); !drop[k] {
			out = append(out, kv)
		}
	}
	return append(out, "RSAP_DISABLE=1")
}

// run executes claude with an argument vector. Never a shell (P11-R13). stdout and stderr
// are returned together because claude prints its diagnostics on either.
func (s *Spawner) run(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, s.cfg.ClaudeBin, args...)
	cmd.Dir = dir
	cmd.Env = s.env
	cmd.WaitDelay = 2 * time.Second // a daemon that inherits our pipes must not hold us
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	out := buf.String()
	if err != nil {
		var ee *exec.Error
		if errors.As(err, &ee) || errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			if ctx.Err() == nil {
				return out, wrapErr(CodeClaudeMissing, err, "cannot run %q: %v", s.cfg.ClaudeBin, err)
			}
		}
		return out, err
	}
	return out, nil
}

// checkClaude runs `claude --version` once and caches a success.
func (s *Spawner) checkClaude(ctx context.Context) error {
	s.verMu.Lock()
	defer s.verMu.Unlock()
	if s.verOK {
		return nil
	}
	vctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := s.run(vctx, "", "--version")
	if err != nil {
		if CodeOf(err) == CodeClaudeMissing {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return wrapErr(CodeClaudeMissing, err, "`%s --version` failed: %v", s.cfg.ClaudeBin, err)
	}
	have := versionRe.FindStringSubmatch(out)
	if have == nil {
		return newErr(CodeUnsupportedVersion, "cannot read a version from %q", firstLine(out))
	}
	want := versionRe.FindStringSubmatch(s.cfg.MinVersion)
	if want != nil && versionLess(have[1:], want[1:]) {
		return newErr(CodeUnsupportedVersion, "Claude Code %s.%s.%s is older than the supported %s",
			have[1], have[2], have[3], s.cfg.MinVersion)
	}
	s.verOK = true
	return nil
}

func versionLess(a, b []string) bool {
	for i := 0; i < 3; i++ {
		x, _ := strconv.Atoi(a[i])
		y, _ := strconv.Atoi(b[i])
		if x != y {
			return x < y
		}
	}
	return false
}

// classifyFailure maps a failed `claude --bg` to one of the stable codes.
func classifyFailure(out string, err error) error {
	l := strings.ToLower(out)
	tail := strings.TrimSpace(out)
	if len(tail) > 400 {
		tail = tail[len(tail)-400:]
	}
	switch {
	case strings.Contains(l, "trust"):
		return wrapErr(CodeNotTrusted, err, "the folder is not trusted by Claude Code: %s", tail)
	case strings.Contains(l, "model") && (strings.Contains(l, "not found") ||
		strings.Contains(l, "issue with the selected model") || strings.Contains(l, "invalid") ||
		strings.Contains(l, "unknown") || strings.Contains(l, "does not exist") ||
		strings.Contains(l, "may not exist")):
		return wrapErr(CodeModelRejected, err, "%s", tail)
	case strings.Contains(l, "agent") && (strings.Contains(l, "not found") ||
		strings.Contains(l, "unknown") || strings.Contains(l, "no such") || strings.Contains(l, "invalid")):
		return wrapErr(CodeAgentUnknown, err, "%s", tail)
	case strings.Contains(l, "already") && strings.Contains(l, "name"):
		return wrapErr(CodeAliasTaken, err, "%s", tail)
	}
	msg := tail
	if err != nil {
		msg = strings.TrimSpace(err.Error() + ": " + tail)
	}
	return wrapErr(CodeSpawnFailed, err, "claude --bg failed: %s", msg)
}

func looksLikeModelError(text string) bool {
	l := strings.ToLower(text)
	return strings.Contains(l, "model") && (strings.Contains(l, "issue with the selected model") ||
		strings.Contains(l, "not found") || strings.Contains(l, "does not exist") ||
		strings.Contains(l, "may not exist") || strings.Contains(l, "invalid model"))
}

// --- ~/.claude/sessions ---------------------------------------------------------------

// sessionFile is the part of <ClaudeHome>/sessions/<pid>.json this package uses. Unknown
// fields are ignored (golden: internal/discover/golden/session-interactive-2.1.336.json).
type sessionFile struct {
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Status    string `json:"status"`
	Waiting   string `json:"waitingFor"` // with status "waiting": such as "permission prompt"
	Cwd       string `json:"cwd"`
	Socket    string `json:"messagingSocketPath"`
	UpdatedAt int64  `json:"updatedAt"`
}

func (s *Spawner) scanSessions() []sessionFile {
	paths, _ := filepath.Glob(filepath.Join(s.cfg.ClaudeHome, "sessions", "*.json"))
	out := make([]sessionFile, 0, len(paths))
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var sf sessionFile
		if json.Unmarshal(b, &sf) != nil || sf.SessionID == "" {
			continue
		}
		if sf.PID == 0 {
			sf.PID, _ = strconv.Atoi(strings.TrimSuffix(filepath.Base(p), ".json"))
		}
		out = append(out, sf)
	}
	return out
}

// findByShort finds the live session file whose sessionId starts with the 8-hex id.
func (s *Spawner) findByShort(short string) (sessionFile, bool) {
	return pick(s.scanSessions(), func(sf sessionFile) bool { return strings.HasPrefix(sf.SessionID, short) })
}

// findBySession finds the session file for a full sessionId. If several exist (a resumed
// session leaves its old file until claude cleans up) a file with a live pid wins, then
// the most recently updated.
func (s *Spawner) findBySession(sessionID string) (sessionFile, bool) {
	return pick(s.scanSessions(), func(sf sessionFile) bool { return sf.SessionID == sessionID })
}

func pick(all []sessionFile, match func(sessionFile) bool) (sessionFile, bool) {
	var c []sessionFile
	for _, sf := range all {
		if match(sf) {
			c = append(c, sf)
		}
	}
	if len(c) == 0 {
		return sessionFile{}, false
	}
	sort.SliceStable(c, func(i, j int) bool {
		ai, aj := pidAlive(c[i].PID), pidAlive(c[j].PID)
		if ai != aj {
			return ai
		}
		return c[i].UpdatedAt > c[j].UpdatedAt
	})
	return c[0], true
}

// pidAlive is `kill -0`, except that a zombie counts as gone: it has exited and only
// waits to be reaped.
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && err != syscall.EPERM {
		return false
	}
	if b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		if i := bytes.LastIndexByte(b, ')'); i >= 0 && i+2 < len(b) && b[i+2] == 'Z' {
			return false
		}
	}
	return true
}

// --- claude agents --------------------------------------------------------------------

// agentEntry is one row of `claude agents --json --all`. For background sessions Claude
// Code gives id, cwd, kind, startedAt, sessionId, name and state, and NO pid or status
// (prds/WAVE0.md section 6), so both are optional here.
type agentEntry struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	State     string `json:"state"`
	Status    string `json:"status"`
	Cwd       string `json:"cwd"`
	PID       int    `json:"pid"`
	StartedAt int64  `json:"startedAt"`
}

func (s *Spawner) fetchAgents(ctx context.Context) ([]agentEntry, error) {
	out, err := s.run(ctx, "", "agents", "--json", "--all")
	if err != nil {
		return nil, wrapErr(CodeSpawnFailed, err, "`claude agents` failed: %v", err)
	}
	out = strings.TrimSpace(out)
	if i := strings.IndexByte(out, '['); i > 0 {
		out = out[i:]
	}
	var rows []agentEntry
	if out == "" {
		return nil, nil
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		return nil, wrapErr(CodeSpawnFailed, err, "`claude agents --json` is not JSON: %v", err)
	}
	return rows, nil
}

// agentsCache caches one `claude agents` result for ttl and shares one in-flight call
// between all callers (PRD-11 P11-R2). Nothing on a health path may use it.
type agentsCache struct {
	ttl   time.Duration
	fetch func(context.Context) ([]agentEntry, error)

	mu     sync.Mutex
	at     time.Time
	val    []agentEntry
	flight *agentsCall
	calls  int // number of real fetches, for tests
}

type agentsCall struct {
	done chan struct{}
	val  []agentEntry
	err  error
}

func newAgentsCache(ttl time.Duration, fetch func(context.Context) ([]agentEntry, error)) *agentsCache {
	return &agentsCache{ttl: ttl, fetch: fetch}
}

func (c *agentsCache) get(ctx context.Context) ([]agentEntry, error) {
	c.mu.Lock()
	if !c.at.IsZero() && time.Since(c.at) < c.ttl {
		v := c.val
		c.mu.Unlock()
		return v, nil
	}
	call := c.flight
	if call == nil {
		call = &agentsCall{done: make(chan struct{})}
		c.flight = call
		c.calls++
		go func() {
			// Detached from any one caller: if the first caller gives up, the others still
			// get their answer.
			fctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			call.val, call.err = c.fetch(fctx)
			c.mu.Lock()
			if call.err == nil {
				c.val, c.at = call.val, time.Now()
			}
			c.flight = nil
			c.mu.Unlock()
			close(call.done)
		}()
	}
	c.mu.Unlock()
	select {
	case <-call.done:
		return call.val, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *agentsCache) invalidate() {
	c.mu.Lock()
	c.at = time.Time{}
	c.mu.Unlock()
}

// sessionRef is what id resolution produces.
type sessionRef struct {
	SessionID string
	PID       int
	Socket    string
}

// resolve maps the 8-hex id to the full sessionId, pid and messaging socket. Fast path:
// the session files. Fallback: `claude agents --json --all`. A session whose file never
// shows up (FileGrace after its sessionId is known) is returned without pid and socket;
// that is not an error, the registry just lacks them until Reconcile.
func (s *Spawner) resolve(ctx context.Context, short string, since time.Time) (sessionRef, error) {
	var known sessionRef
	var knownAt time.Time
	tick := time.NewTicker(s.cfg.PollInterval)
	defer tick.Stop()
	for {
		if sf, ok := s.findByShort(short); ok {
			return sessionRef{SessionID: sf.SessionID, PID: sf.PID, Socket: sf.Socket}, nil
		}
		if known.SessionID == "" && time.Since(since) >= agentsFallbackAfter {
			if rows, err := s.agents.get(ctx); err == nil {
				for _, r := range rows {
					if r.ID == short || (r.SessionID != "" && strings.HasPrefix(r.SessionID, short)) {
						known = sessionRef{SessionID: r.SessionID, PID: r.PID}
						knownAt = time.Now()
						break
					}
				}
			} else if ctx.Err() != nil {
				return sessionRef{}, ctx.Err()
			}
		}
		if known.SessionID != "" {
			if sf, ok := s.findBySession(known.SessionID); ok {
				return sessionRef{SessionID: sf.SessionID, PID: sf.PID, Socket: sf.Socket}, nil
			}
			if time.Since(knownAt) >= s.cfg.FileGrace {
				return known, nil
			}
		}
		select {
		case <-ctx.Done():
			return sessionRef{}, ctx.Err()
		case <-tick.C:
		}
	}
}
