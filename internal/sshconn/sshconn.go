// Package sshconn carries a mesh link inside an SSH connection (PRD-32 P32-R4), for machines that only SSH can
// reach. Dial starts the system's ssh client with a stdio forward (`ssh -W 127.0.0.1:<port>`) and returns its
// standard input and output as a net.Conn. SSH only carries the bytes: the mesh's own mTLS runs inside and is what
// authenticates the machines.
//
// The user's SSH configuration applies (host aliases, keys, agent, known hosts, jump hosts). BatchMode makes ssh
// fail instead of asking for anything.
package sshconn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
)

// Scheme starts an address that is reached through SSH.
const Scheme = "ssh://"

// DefaultMeshPort is the mesh port on the far side when the address names none.
const DefaultMeshPort = 7777

// Is reports whether addr is an ssh:// address.
func Is(addr string) bool { return strings.HasPrefix(addr, Scheme) }

// Target is a parsed ssh://[user@]host[:sshport][/meshport].
type Target struct {
	User, Host string
	Port       int // of the SSH server; 0: what ssh's configuration says
	MeshPort   int // dialled on 127.0.0.1 of the far machine
}

// Neither may start with "-": ssh must never read one as an option.
var (
	userRE = lazyre.New(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,63}$`)
	hostRE = lazyre.New(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,252}$`)
)

// ValidHost reports whether h is a host name or an IP address. Neither ssh nor a shell reads anything else into it.
func ValidHost(h string) bool { return hostRE.MatchString(h) || net.ParseIP(h) != nil }

// Parse reads an ssh:// address.
func Parse(addr string) (Target, error) {
	bad := func(why string) (Target, error) {
		return Target{}, fmt.Errorf("bad ssh address %q: %s (want ssh://[user@]host[:port][/mesh-port])", addr, why)
	}
	if !Is(addr) {
		return bad("it does not start with " + Scheme)
	}
	u, err := url.Parse(addr)
	if err != nil {
		return Target{}, errors.New("bad ssh address: want ssh://[user@]host[:port][/mesh-port]") // err quotes a password
	}
	t := Target{Host: u.Hostname(), MeshPort: DefaultMeshPort}
	if u.User != nil {
		if _, has := u.User.Password(); has {
			return Target{}, errors.New("bad ssh address: a password in it is not supported (use a key or an agent)")
		}
		if t.User = u.User.Username(); !userRE.MatchString(t.User) {
			return bad("bad user")
		}
	}
	if !ValidHost(t.Host) {
		return bad("bad host")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return bad("unexpected text at its end")
	}
	port := func(s string) (int, bool) {
		n, err := strconv.Atoi(s)
		return n, err == nil && n > 0 && n < 65536
	}
	ok := true
	if p := u.Port(); p != "" {
		if t.Port, ok = port(p); !ok {
			return bad("bad port")
		}
	}
	if p := strings.Trim(u.Path, "/"); p != "" {
		if t.MeshPort, ok = port(p); !ok {
			return bad("bad mesh port")
		}
	}
	return t, nil
}

// String is the address in the form Parse reads.
func (t Target) String() string {
	var b strings.Builder
	b.WriteString(Scheme)
	if t.User != "" {
		b.WriteString(t.User + "@")
	}
	if strings.Contains(t.Host, ":") {
		b.WriteString("[" + t.Host + "]")
	} else {
		b.WriteString(t.Host)
	}
	if t.Port != 0 {
		fmt.Fprintf(&b, ":%d", t.Port)
	}
	if t.MeshPort != DefaultMeshPort {
		fmt.Fprintf(&b, "/%d", t.MeshPort)
	}
	return b.String()
}

var client = struct {
	mu      sync.Mutex
	binary  string
	timeout time.Duration
}{binary: "ssh", timeout: 10 * time.Second}

// Configure sets the ssh client to run and how long it may take to connect ("" and 0 keep the current values).
func Configure(binary string, timeout time.Duration) {
	client.mu.Lock()
	defer client.mu.Unlock()
	if binary != "" {
		client.binary = binary
	}
	if timeout > 0 {
		client.timeout = timeout
	}
}

func configured() (string, time.Duration) {
	client.mu.Lock()
	defer client.mu.Unlock()
	return client.binary, client.timeout
}

// Args are ssh's arguments up to and including the destination.
func (t Target) Args(opts ...string) []string { return t.args(false, opts) }

func (t Target) args(interactive bool, opts []string) []string {
	_, timeout := configured()
	a := []string{"-T"}
	if !interactive {
		a = append(a, "-o", "BatchMode=yes")
	}
	a = append(a, "-o", fmt.Sprintf("ConnectTimeout=%d", max(1, int(timeout/time.Second))))
	a = append(a, opts...)
	if t.Port != 0 {
		a = append(a, "-p", strconv.Itoa(t.Port))
	}
	if t.User != "" {
		a = append(a, "-l", t.User)
	}
	return append(a, "--", t.Host)
}

// Dial connects to the mesh port of the far machine. The returned connection outlives ctx, which bounds only the
// start; closing it ends the ssh process. ssh connects in the background, so its failure (unknown host key, no
// permission) shows as the error of the first Read, with what ssh printed.
func Dial(ctx context.Context, addr string) (net.Conn, error) {
	t, err := Parse(addr)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bin, _ := configured()
	return start(t.String(), exec.Command(bin, t.Args("-W", fmt.Sprintf("127.0.0.1:%d", t.MeshPort))...))
}

// Command is one remote command to run over SSH (PRD-35).
type Command struct {
	Target      Target
	Opts        []string // more ssh options
	Remote      string   // the far login shell parses it: a constant with validated tokens in it, never user input
	AgentSock   string   // SSH_AUTH_SOCK for this process; "": what this process has
	Interactive bool     // ssh may ask on the terminal (an unknown host key)
}

// Run starts c and returns its standard input and output. As with Dial, a failure of ssh shows at the first Read.
func Run(ctx context.Context, c Command) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bin, _ := configured()
	cmd := exec.Command(bin, append(c.Target.args(c.Interactive, c.Opts), c.Remote)...)
	if c.AgentSock != "" {
		cmd.Env = append(os.Environ(), "SSH_AUTH_SOCK="+c.AgentSock)
	}
	return startIn(c.Target.String(), cmd, !c.Interactive)
}

// start runs cmd with one end of a socket pair as its stdin and stdout and returns the other. A socket, unlike a
// pair of pipes, has the deadlines that TLS needs.
func start(name string, cmd *exec.Cmd) (net.Conn, error) { return startIn(name, cmd, true) }

// startIn is start; without ownGroup ssh stays in the terminal's foreground group, from where it may ask questions.
func startIn(name string, cmd *exec.Cmd, ownGroup bool) (net.Conn, error) {
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, fmt.Errorf("ssh: socketpair: %w", err)
	}
	ours, theirs := os.NewFile(uintptr(fds[0]), "ssh"), os.NewFile(uintptr(fds[1]), "ssh-child")
	defer theirs.Close()
	nc, err := net.FileConn(ours)
	ours.Close()
	if err != nil {
		return nil, fmt.Errorf("ssh: %w", err)
	}
	c := &conn{Conn: nc, name: name, cmd: cmd, group: ownGroup, exited: make(chan struct{})}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = theirs, theirs, &c.stderr
	cmd.WaitDelay = time.Second // a connection-sharing master in the background may keep stderr open
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: ownGroup}
	if err := cmd.Start(); err != nil {
		nc.Close()
		return nil, fmt.Errorf("cannot run ssh: %w", err)
	}
	go func() {
		_ = cmd.Wait()
		close(c.exited)
	}()
	return c, nil
}

// conn is the ssh process seen as a connection.
type conn struct {
	net.Conn
	name   string
	cmd    *exec.Cmd
	group  bool // cmd leads its own process group
	stderr tail
	exited chan struct{}
	once   sync.Once
	closed bool // set under once
	mu     sync.Mutex
}

func (c *conn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	return n, c.explain(err)
}

func (c *conn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	return n, c.explain(err)
}

// explain replaces "end of file" by what ssh said when ssh is what failed.
func (c *conn) explain(err error) error {
	if err == nil || errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, net.ErrClosed) {
		return err
	}
	select {
	case <-c.exited:
	case <-time.After(2 * time.Second):
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if msg := c.stderr.String(); msg != "" && !c.closed {
		return fmt.Errorf("ssh: %s", msg)
	}
	return err
}

// Close ends the connection and ssh, with the helpers ssh started (a ProxyCommand).
func (c *conn) Close() error {
	var err error
	c.once.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		err = c.Conn.Close()
		select {
		case <-c.exited: // reaped: its process ID may be another's by now
		default:
			pid := c.cmd.Process.Pid
			if c.group {
				pid = -pid
			}
			_ = syscall.Kill(pid, syscall.SIGTERM)
			go func() {
				select {
				case <-c.exited:
				case <-time.After(2 * time.Second):
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}()
		}
	})
	return err
}

// RemoteAddr is the ssh:// address: not a host:port, so nobody takes it for the far machine's network address.
func (c *conn) RemoteAddr() net.Addr { return addr(c.name) }

type addr string

func (addr) Network() string  { return "ssh" }
func (a addr) String() string { return string(a) }

// tail keeps the end of what ssh printed, on one line.
type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > 1024 {
		t.b = append([]byte(nil), t.b[len(t.b)-1024:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(strings.Fields(string(bytes.ToValidUTF8(t.b, nil))), " ")
}
