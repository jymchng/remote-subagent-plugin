// Package sshhost is the sponsor's side of SSH guests (PRD-35): the table of registered hosts, the probe of a host,
// and the delivery of the rsap binary to it. Everything that runs on a host is one of three fixed commands (remote.go).
package sshhost

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
	"github.com/jymchng/remote-subagent-plugin/internal/sshconn"
)

// Stable error codes (P35-R17).
const (
	CodeUnreachable = "ssh_unreachable"
	CodeAuth        = "ssh_auth_failed"
	CodeHostKey     = "ssh_host_key_unknown"
	CodePlatform    = "ssh_unsupported_platform"
	CodeAdhoc       = "ssh_adhoc_disabled"
	CodeNoExec      = "guest_noexec"
	CodeBootstrap   = "guest_bootstrap_failed"
	CodeBusy        = "guest_busy"
	CodeClaude      = "claude_missing"
	CodeUnknown     = "machine_unknown"
	CodeBadRequest  = "bad_request"
)

// Error carries a stable code.
type Error struct{ Code, Msg string }

func (e *Error) Error() string     { return e.Msg }
func (e *Error) ErrorCode() string { return e.Code }

// Errorf makes an Error.
func Errorf(code, format string, a ...any) error { return &Error{code, fmt.Sprintf(format, a...)} }

// Values of Host.Auto: may `--machine auto` choose the host?
const (
	AutoWarm = "true" // while its guest is attached
	AutoOff  = "false"
	AutoCold = "cold" // also when a guest has to be started first
)

// Host is one registered host.
type Host struct {
	Name            string `json:"name"`
	Dest            string `json:"dest"` // [user@]host, or a Host of ~/.ssh/config
	Port            int    `json:"port,omitempty"`
	Identity        string `json:"identity,omitempty"`
	Auto            string `json:"auto,omitempty"` // "" = AutoWarm
	ForwardSettings bool   `json:"forward_settings,omitempty"`
	// ForwardLogins came with 2.13.0: a host registered before goes on getting the settings of Claude Code only.
	ForwardLogins bool   `json:"forward_logins,omitempty"`
	Discover      bool   `json:"discover,omitempty"`
	GuestDir      string `json:"guest_dir,omitempty"`
	ClaudePath    string `json:"claude_path,omitempty"`
	AdHoc         bool   `json:"adhoc,omitempty"` // named in a spawn, not registered

	// Pin is the fingerprint of the certificate of the guest that was started there ("" when there is none). A
	// daemon that starts attaches to these guests again.
	Pin string `json:"pin,omitempty"`
}

var (
	pathRE    = lazyre.New(`^/[A-Za-z0-9._/-]+$`)
	idRE      = lazyre.New(`^[0-9a-f]{12}$`)
	shaRE     = lazyre.New(`^[0-9a-f]{64}$`)
	nonNameRE = lazyre.New(`[^a-z0-9]+`)
)

// Target parses the destination.
func (h Host) Target() (sshconn.Target, error) {
	t, err := sshconn.Parse(sshconn.Scheme + h.Dest)
	if err != nil || t.Port != 0 || strings.Contains(h.Dest, "/") {
		return t, fmt.Errorf("bad destination %q: want [user@]host or a Host of ~/.ssh/config, and --port for a port", h.Dest)
	}
	t.Port = h.Port
	return t, nil
}

// Validate checks every field that ends up on a command line or in the script.
func (h Host) Validate() error {
	if !entity.ValidMachine(h.Name) || h.Name == "auto" {
		return fmt.Errorf("bad host name %q: want lowercase letters, digits and dashes", h.Name)
	}
	if _, err := h.Target(); err != nil {
		return err
	}
	if h.Port < 0 || h.Port > 65535 {
		return fmt.Errorf("bad port %d", h.Port)
	}
	switch h.Auto {
	case "", AutoWarm, AutoOff, AutoCold:
	default:
		return fmt.Errorf("--auto %q: want true, false or cold", h.Auto)
	}
	for what, p := range map[string]string{"identity file": h.Identity, "claude path": h.ClaudePath} {
		if p != "" && (!filepath.IsAbs(p) || strings.ContainsAny(p, "\n\r\x00")) {
			return fmt.Errorf("the %s must be an absolute path, not %q", what, p)
		}
	}
	if d := h.GuestDir; d != "" && (!pathRE.MatchString(d) || filepath.Clean(d) != d || strings.Count(d, "/") < 2) {
		return fmt.Errorf("bad guest directory %q: want an absolute path of at least two parts, of letters, digits and ._-", d)
	}
	return nil
}

// AdHoc makes a Host of an ssh:// address used in a spawn (P35-R3).
func AdHoc(addr string) (Host, error) {
	t, err := sshconn.Parse(addr)
	if err != nil {
		return Host{}, err
	}
	if t.MeshPort != sshconn.DefaultMeshPort {
		return Host{}, fmt.Errorf("bad ssh address %q: want ssh://[user@]host[:port]", addr)
	}
	name := strings.Trim(nonNameRE.ReplaceAllString(strings.ToLower("ssh-"+t.Host), "-"), "-")
	for name != "" && !entity.ValidMachine(name) {
		name = strings.TrimRight(name[:len(name)-1], "-")
	}
	h := Host{Name: name, Dest: t.Host, Port: t.Port, AdHoc: true}
	if strings.Contains(t.Host, ":") {
		h.Dest = "[" + t.Host + "]"
	}
	if t.User != "" {
		h.Dest = t.User + "@" + h.Dest
	}
	return h, h.Validate()
}

// Table is the registered hosts, kept in a file.
type Table struct {
	path string
	mu   sync.Mutex
	m    map[string]Host
}

// Open reads the table; a missing file is an empty one.
func Open(path string) (*Table, error) {
	t := &Table{path: path, m: map[string]Host{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return t, err
	}
	var hs []Host
	if err := json.Unmarshal(b, &hs); err != nil {
		return t, fmt.Errorf("%s: %w", path, err)
	}
	for _, h := range hs {
		if err := h.Validate(); err != nil {
			return t, fmt.Errorf("%s: %w", path, err)
		}
		t.m[h.Name] = h
	}
	return t, nil
}

// Get returns the host called name.
func (t *Table) Get(name string) (Host, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	h, ok := t.m[name]
	return h, ok
}

// All lists the hosts by name.
func (t *Table) All() []Host {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sorted()
}

// Idle reports, without waiting, that there are no hosts. While the table is being changed it is false.
func (t *Table) Idle() bool {
	if !t.mu.TryLock() {
		return false
	}
	defer t.mu.Unlock()
	return len(t.m) == 0
}

func (t *Table) sorted() []Host {
	out := make([]Host, 0, len(t.m))
	for _, h := range t.m {
		out = append(out, h)
	}
	slices.SortFunc(out, func(a, b Host) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Put stores h, replacing the host of that name.
func (t *Table) Put(h Host) error {
	if err := h.Validate(); err != nil {
		return err
	}
	return t.change(func() { t.m[h.Name] = h })
}

// SetPin records the certificate of the host's guest; it does nothing for an unknown host.
func (t *Table) SetPin(name, pin string) error {
	return t.change(func() {
		if h, ok := t.m[name]; ok {
			h.Pin = pin
			t.m[name] = h
		}
	})
}

// Remove forgets a host.
func (t *Table) Remove(name string) error { return t.change(func() { delete(t.m, name) }) }

func (t *Table) change(f func()) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	f()
	b, err := json.MarshalIndent(t.sorted(), "", "  ")
	if err != nil {
		return err
	}
	tmp := t.path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, t.path)
}
