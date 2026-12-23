// Package guest is what runs on the far side of an SSH guest (PRD-35): `rsap guest serve` prepares and starts the
// guest daemon for a sponsor, `rsap guest attach` joins an SSH channel to that daemon's socket. The daemon itself is
// the ordinary one (internal/daemon) in guest mode. The sponsor's side is internal/sshhost.
package guest

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/sshhost"
)

// State is RSAP_HOME/guest.json: what the guest daemon runs with.
type State struct {
	MeshID   string `json:"mesh_id"`
	Machine  string `json:"machine"` // the host's name at its sponsor
	Sponsor  string `json:"sponsor"`
	Claude   string `json:"claude"` // absolute path
	Path     string `json:"path"`   // PATH for the sessions: a login shell's
	Discover bool   `json:"discover,omitempty"`
	NoAuto   bool   `json:"no_auto,omitempty"`
	Settings bool   `json:"settings,omitempty"` // the sponsor's claude-settings.json was sent along
	IdleExit int64  `json:"idle_exit_ms"`
	Bin      string `json:"bin"` // the binary the daemon was started with
}

// Request is the sponsor's one line to `rsap guest serve`.
type Request struct {
	Op       string `json:"op"` // start or promote
	State    State  `json:"state"`
	CA       string `json:"ca"`                 // the mesh CA's certificate, PEM
	Settings string `json:"settings,omitempty"` // contents of claude-settings.json
	// Logins are the login files of other coding agents, by agent.
	Logins   map[string]string `json:"logins,omitempty"`
	Takeover bool              `json:"takeover,omitempty"`
	Token    string            `json:"token,omitempty"` // promote: the join token
	// Elsewhere is the other member that has a guest of this name now. It must be this very guest.
	Elsewhere string `json:"elsewhere,omitempty"`
}

// Reply is the answer.
type Reply struct {
	Code    string `json:"code,omitempty"`
	Error   string `json:"error,omitempty"`
	Pin     string `json:"pin,omitempty"` // fingerprint of the guest's certificate
	Started bool   `json:"started,omitempty"`
	Was     string `json:"was,omitempty"`  // takeover: the sponsor before
	Port    int    `json:"port,omitempty"` // promote: the new member's mesh port, on its loopback address
	Note    string `json:"note,omitempty"`
	// Join is not the last answer to a promotion: the sponsor passes it on to whoever admits members, and sends the
	// pki.JoinResponse back on one line.
	Join *pki.JoinRequest `json:"join,omitempty"`
}

func (r *Reply) fail(err error) {
	r.Code = sshhost.CodeBootstrap
	var ce interface{ ErrorCode() string }
	if errors.As(err, &ce) {
		r.Code = ce.ErrorCode()
	}
	r.Error = err.Error()
}

func statePath(home string) string { return filepath.Join(home, "guest.json") }

// Socket is where the guest daemon listens for its sponsor.
func Socket(home string) string { return filepath.Join(home, "guest.sock") }

func adminSocket(home string) string { return filepath.Join(home, "rsapd.sock") }

// WorkDir holds the sessions' working directories. It is beside the guest's home because a purge deletes that.
func WorkDir(home string) string {
	return filepath.Join(filepath.Dir(home), "work-"+filepath.Base(home))
}

// Load reads the state; the error is os.ErrNotExist when there is no guest.
func Load(home string) (State, error) {
	var st State
	b, err := os.ReadFile(statePath(home))
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(b, &st)
}

func save(home string, st State) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(statePath(home), append(b, '\n'))
}

func writeFile(path string, b []byte) error {
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// lock keeps two sponsors, or a sponsor and an attach, from starting or stopping the daemon at once.
func lock(home string) (func(), error) {
	f, err := os.OpenFile(home+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// Running reports whether the guest daemon answers.
func Running(home string) bool {
	c, err := net.DialTimeout("unix", adminSocket(home), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// start runs the guest daemon detached from this SSH session and waits until it is ready.
func start(home string, st State) error {
	if err := os.MkdirAll(filepath.Join(home, "log"), 0o700); err != nil {
		return err
	}
	out := filepath.Join(home, "log", "rsapd.out")
	f, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	c := exec.Command(st.Bin, "guest", "serve", "--foreground", "--home", home)
	c.Stdout, c.Stderr = f, f
	c.Dir = home
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return err
	}
	gone := make(chan error, 1)
	go func() { gone <- c.Wait() }()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); {
		if Running(home) {
			return nil
		}
		select {
		case err := <-gone:
			b, _ := os.ReadFile(out)
			return fmt.Errorf("the guest daemon ended at once (%v): %s", err, strings.Join(strings.Fields(string(b[max(0, len(b)-600):])), " "))
		case <-time.After(30 * time.Millisecond):
		}
	}
	return errors.New("the guest daemon did not become ready within 20 s")
}

// stop ends the guest daemon; its sessions keep running.
func stop(home string) error {
	if !Running(home) {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(home, "rsapd.pid"))
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		return errors.New("bad rsapd.pid")
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
		if syscall.Kill(pid, 0) != nil && !Running(home) {
			return nil
		}
	}
	return errors.New("the old guest daemon did not stop within 15 s")
}

func prepare(home string, q Request, exe string) (r Reply, err error) {
	st := q.State
	st.Bin = exe
	if err := os.MkdirAll(home, 0o700); err != nil {
		return r, err
	}
	old, err := Load(home)
	if err == nil {
		if old.Sponsor != st.Sponsor && !q.Takeover {
			return r, sshhost.Errorf(sshhost.CodeBusy, "a guest there already works for %s: reach it through %s, or take it over with `rsap ssh attach %s --takeover`", old.Sponsor, old.Sponsor, st.Machine)
		}
		if old.Machine != st.Machine { // its sessions' addresses contain the name
			return r, sshhost.Errorf(sshhost.CodeBusy, "the guest there is called %s: register the host under that name", old.Machine)
		}
		if old.Sponsor != st.Sponsor {
			r.Was = old.Sponsor
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return r, err
	} else if q.Elsewhere != "" {
		return r, sshhost.Errorf(sshhost.CodeBusy, "%s has a guest called %s on another host: register this one under another name", q.Elsewhere, st.Machine)
	}
	id, err := pki.LoadGuest(home, st.MeshID, st.Machine)
	if err != nil || string(id.CACert()) != q.CA {
		if id, err = pki.NewGuest(home, st.MeshID, st.Machine, []byte(q.CA)); err != nil {
			return r, err
		}
		old = State{} // the daemon holds the old one
	}
	r.Pin = id.Fingerprint()
	settings := filepath.Join(home, "claude-settings.json")
	switch cur, _ := os.ReadFile(settings); {
	case q.Settings != "":
		st.Settings = true
		if string(cur) != q.Settings {
			if err := writeFile(settings, []byte(q.Settings)); err != nil {
				return r, err
			}
		}
	default:
		if err := os.Remove(settings); err != nil && !errors.Is(err, os.ErrNotExist) {
			return r, err
		}
	}
	if err := putLogins(home, q.Logins, os.Environ()); err != nil {
		return r, err
	}
	if old == st && Running(home) {
		return r, nil
	}
	if err := stop(home); err != nil { // another version, sponsor or setting: the sessions do not notice
		return r, err
	}
	if err := save(home, st); err != nil {
		return r, err
	}
	r.Started = true
	return r, start(home, st)
}

// Serve answers one request on in and out. promote does the part of a promotion that the commands implement.
func Serve(home, exe string, in io.Reader, out io.Writer, promote func(home string, q Request, send func(pki.JoinRequest) (pki.JoinResponse, error)) (Reply, error)) error {
	br := bufio.NewReader(io.LimitReader(in, 4<<20))
	line, err := br.ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("no request: %w", err)
	}
	var q Request
	var r Reply
	if err := json.Unmarshal(line, &q); err != nil {
		return fmt.Errorf("bad request: %w", err)
	}
	unlock, err := lock(home)
	if err != nil {
		r.fail(err)
		return answer(out, r)
	}
	defer unlock()
	switch {
	case sshhost.MeshShort(q.State.MeshID) != filepath.Base(home):
		err = errors.New("the request is for another mesh")
	case q.Op == "start":
		r, err = prepare(home, q, exe)
	case q.Op == "promote":
		var st State
		if st, err = Load(home); err == nil && st.Sponsor != q.State.Sponsor {
			err = sshhost.Errorf(sshhost.CodeBusy, "the guest works for %s", st.Sponsor)
		}
		if err == nil {
			r, err = promote(home, q, func(jr pki.JoinRequest) (resp pki.JoinResponse, err error) {
				if err := answer(out, Reply{Join: &jr}); err != nil {
					return resp, err
				}
				line, err := br.ReadBytes('\n')
				if err != nil {
					return resp, err
				}
				return resp, json.Unmarshal(line, &resp)
			})
		}
	default:
		err = fmt.Errorf("unknown request %q", q.Op)
	}
	if err != nil {
		r.fail(err)
	}
	return answer(out, r)
}

func answer(out io.Writer, r Reply) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = out.Write(append(append([]byte("\n"), b...), '\n')) // on a line of its own, whatever came before
	return err
}

// Stop ends the guest daemon for a promotion.
func Stop(home string) error { return stop(home) }

// Attach joins in and out to the daemon's socket, starting the daemon if it has gone (a reboot, the idle exit).
func Attach(home string, in io.Reader, out io.Writer) error {
	c, err := func() (net.Conn, error) {
		unlock, err := lock(home)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if !Running(home) {
			st, err := Load(home)
			if err != nil {
				return nil, errors.New("there is no guest any more")
			}
			if err := start(home, st); err != nil {
				return nil, err
			}
		}
		return net.Dial("unix", Socket(home))
	}()
	if err != nil {
		fmt.Fprintf(out, "\n%s%s\n", sshhost.Attached, strings.Join(strings.Fields(err.Error()), " "))
		return err
	}
	defer c.Close()
	if _, err := fmt.Fprintf(out, "\n%sok\n", sshhost.Attached); err != nil {
		return err
	}
	done := make(chan error, 2) // whichever side ends first ends both
	go func() { _, err := io.Copy(c, in); done <- err }()
	go func() { _, err := io.Copy(out, c); done <- err }()
	return <-done
}
