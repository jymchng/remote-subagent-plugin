package sshhost

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/sshconn"
)

//go:embed script.sh
var script string

// shellCommand reads the script, and what the script asks for, from standard input.
const shellCommand = "exec sh -s"

// BootstrapTimeout bounds everything that happens before the guest's link.
const BootstrapTimeout = 3 * time.Minute

const maxLine = 64 << 10 // the PATH of a login shell can be long

// Client runs commands on one host.
type Client struct {
	Host        Host
	MeshShort   string // MeshShort(mesh ID)
	AgentSock   string // the caller's SSH_AUTH_SOCK (P35-R13)
	Interactive bool   // ssh may ask on the terminal
}

// MeshShort is the first 12 hex digits of a mesh ID.
func MeshShort(id string) string {
	id = strings.ReplaceAll(id, "-", "")
	return id[:min(len(id), 12)]
}

func (c Client) run(ctx context.Context, remote string, opts ...string) (net.Conn, error) {
	t, err := c.Host.Target()
	if err != nil {
		return nil, Errorf(CodeBadRequest, "%v", err)
	}
	if c.Host.Identity != "" {
		opts = append(opts, "-i", c.Host.Identity)
	}
	conn, err := sshconn.Run(ctx, sshconn.Command{Target: t, Opts: opts, Remote: remote, AgentSock: c.AgentSock, Interactive: c.Interactive})
	if err != nil {
		return nil, Errorf(CodeUnreachable, "%v", err)
	}
	return conn, nil
}

// Probe is what the script found (P35-R4).
type Probe struct {
	OS            string   `json:"os"` // as Go names them
	Arch          string   `json:"arch"`
	Base          string   `json:"base"`   // the directory guests live in
	Claude        string   `json:"claude"` // absolute path, "" when there is none
	ClaudeVersion string   `json:"claude_version"`
	Agents        []string `json:"agents,omitempty"` // other coding agents there (PRD-37)
	Path          string   `json:"-"`                // the PATH of a login shell
	Login         string   `json:"login"`            // is Claude Code logged in: yes, no or unknown
	DiskFree      int64    `json:"disk_free_bytes"`
	RAMFree       int64    `json:"ram_free_bytes"` // 0 = unknown
	Guest         string   `json:"guest"`          // none, stopped or running
	Exec          string   `json:"-"`              // "ok", else why files there cannot be run
	Have          bool     `json:"-"`              // the binary asked for is there
}

// Session is the script running on a host, after its probe.
type Session struct {
	Probe Probe
	c     net.Conn
	r     *bufio.Reader
	stop  func() bool
	host  Host
	ready bool // the script waits for requests
	once  sync.Once
}

// Close ends the script and waits a moment for it: it removes the directories it made for nothing.
func (s *Session) Close() {
	s.once.Do(func() {
		if s.ready {
			_ = s.c.SetDeadline(time.Now().Add(3 * time.Second))
			if _, err := io.WriteString(s.c, "bye\n"); err == nil {
				_ = s.read(context.Background(), "bye", map[string]string{})
			}
		}
		s.stop()
		s.c.Close()
	})
}

// Open runs the probe on the host. sha is the checksum of the binary the host should have; "" asks for none.
func (c Client) Open(ctx context.Context, sha string) (*Session, error) {
	if !idRE.MatchString(c.MeshShort) || (sha != "" && !shaRE.MatchString(sha)) {
		return nil, Errorf(CodeBadRequest, "bad mesh id or checksum")
	}
	if err := c.Host.Validate(); err != nil {
		return nil, Errorf(CodeBadRequest, "%v", err)
	}
	conn, err := c.run(ctx, shellCommand)
	if err != nil {
		return nil, err
	}
	s := &Session{c: conn, r: bufio.NewReaderSize(conn, maxLine), host: c.Host}
	s.stop = context.AfterFunc(ctx, func() { conn.Close() })
	text := fmt.Sprintf("ID=%s SHA=%s GUEST_DIR=%s\n%s", c.MeshShort, sha, c.Host.GuestDir, script)
	kv := map[string]string{}
	if _, err = io.WriteString(conn, text); err != nil {
		err = s.failure(ctx, err)
	} else {
		err = s.read(ctx, "probe", kv)
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	s.ready = true
	kib := func(k string) int64 { n, _ := strconv.ParseInt(kv[k], 10, 64); return n << 10 }
	s.Probe = Probe{OS: strings.ToLower(kv["os"]), Arch: goArch(kv["arch"]), Base: kv["base"], Claude: kv["claude"],
		ClaudeVersion: kv["version"], Agents: strings.Fields(kv["agents"]), Path: kv["path"], Login: kv["login"], DiskFree: kib("disk"), RAMFree: kib("ram"),
		Guest: kv["guest"], Exec: kv["exec"], Have: kv["have"] == "yes"}
	if c.Host.ClaudePath != "" {
		s.Probe.Claude = c.Host.ClaudePath
	}
	return s, nil
}

// read collects "@@key=value" lines up to the one with the key last. Anything else (a login banner) is skipped.
func (s *Session) read(ctx context.Context, last string, into map[string]string) error {
	for total := 0; total < 4*maxLine; {
		line, err := s.r.ReadSlice('\n')
		total += len(line)
		if err != nil {
			if errors.Is(err, bufio.ErrBufferFull) {
				continue // longer than any line of ours
			}
			return s.failure(ctx, err)
		}
		k, v, ok := strings.Cut(strings.TrimRight(string(line), "\r\n"), "=")
		if k, tagged := strings.CutPrefix(k, "@@"); tagged && ok {
			into[k] = v
			if k == last {
				return nil
			}
		}
	}
	return Errorf(CodeBootstrap, "%s prints too much at login", s.host.Name)
}

func (s *Session) failure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return Errorf(CodeUnreachable, "%s did not answer in time", s.host.Name)
	}
	return Classify(s.host, err)
}

// Classify gives a failure of ssh its code.
func Classify(h Host, err error) error {
	var known *Error
	if errors.As(err, &known) {
		return err
	}
	msg := strings.TrimPrefix(err.Error(), "ssh: ")
	switch {
	case strings.Contains(msg, "IDENTIFICATION HAS CHANGED"):
		return Errorf(CodeHostKey, "the host key of %s is not the one accepted earlier. Unless the machine was reinstalled, somebody may be in between: do not go on. If it was, remove the old key with `ssh-keygen -R` and run `rsap ssh test %s` in a terminal", h.Name, h.Name)
	case strings.Contains(msg, "Host key verification failed"):
		fix := "rsap ssh test " + h.Name
		if h.AdHoc {
			fix = "ssh " + h.Dest
			if h.Port != 0 {
				fix = fmt.Sprintf("ssh -p %d %s", h.Port, h.Dest)
			}
		}
		return Errorf(CodeHostKey, "the host key of %s is not known yet: run `%s` in a terminal and accept it", h.Name, fix)
	case strings.Contains(msg, "Permission denied"), strings.Contains(msg, "Too many authentication failures"):
		return Errorf(CodeAuth, "%s refused the login: %s. `rsap ssh add` takes a key file with --identity", h.Name, msg)
	case errors.Is(err, io.EOF):
		return Errorf(CodeUnreachable, "the SSH connection to %s ended without an answer", h.Name)
	}
	return Errorf(CodeUnreachable, "cannot reach %s with ssh: %s", h.Name, msg)
}

// Check says why a guest cannot run on the host, nil if one can.
func (s *Session) Check() error {
	p, h := s.Probe, s.host
	switch {
	case !Supported(p.OS, p.Arch):
		return Errorf(CodePlatform, "%s is %s/%s: guests run on linux and darwin, amd64 and arm64", h.Name, p.OS, p.Arch)
	case p.Exec != "ok":
		why := p.Exec
		if why == "" {
			why = "files in " + p.Base + " cannot be run (is it mounted noexec?)"
		}
		return Errorf(CodeNoExec, "%s: %s. Choose another directory with --guest-dir of `rsap ssh add`", h.Name, why)
	case !pathRE.MatchString(p.Base):
		return Errorf(CodeBootstrap, "%s: the path of the home directory has characters RSAP does not put into a command. Choose a directory with --guest-dir", h.Name)
	case p.Claude == "" && len(p.Agents) == 0:
		return Errorf(CodeClaude, "%s has no Claude Code (nor codex, fdx, onlybash or opencode): install it there, or name it with --claude-path of `rsap ssh add`", h.Name)
	}
	return nil
}

// Supported reports whether rsap is built for a platform (D23).
func Supported(goos, goarch string) bool {
	return (goos == "linux" || goos == "darwin") && (goarch == "amd64" || goarch == "arm64")
}

func goArch(s string) string {
	switch s {
	case "x86_64":
		return "amd64"
	case "aarch64":
		return "arm64"
	}
	return s
}

// Upload sends the binary at path; its checksum is the one Open was given.
func (s *Session) Upload(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return Errorf(CodeBootstrap, "%v", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Errorf(CodeBootstrap, "%v", err)
	}
	if s.Probe.DiskFree > 0 && s.Probe.DiskFree < 2*st.Size() {
		return Errorf("resource_exhausted", "%s has too little free disk for the rsap binary", s.host.Name)
	}
	kv := map[string]string{}
	if _, err := fmt.Fprintf(s.c, "upload %d\n", st.Size()); err != nil {
		return s.failure(ctx, err)
	}
	// Some shells read their input in blocks: send nothing more until the script is reading the file.
	if err := s.read(ctx, "ready", kv); err != nil {
		return err
	}
	if _, err := io.Copy(s.c, io.LimitReader(f, st.Size())); err != nil {
		return s.failure(ctx, err)
	}
	if err := s.read(ctx, "upload", kv); err != nil {
		return err
	}
	if kv["upload"] != "ok" {
		return Errorf(CodeBootstrap, "sending rsap to %s failed: %s", s.host.Name, kv["upload"])
	}
	s.Probe.Have = true
	return nil
}

// Purge deletes the guest and all it wrote; it returns what stays: the directory with the user's
// work, and logins of other agents that changed after RSAP put them there.
func (s *Session) Purge(ctx context.Context) (left []string, err error) {
	kv := map[string]string{}
	if _, err := io.WriteString(s.c, "purge\n"); err != nil {
		return nil, s.failure(ctx, err)
	}
	err = s.read(ctx, "purge", kv)
	if kv["left"] != "" {
		left = append(left, kv["left"])
	}
	for _, a := range strings.Fields(kv["logins"]) {
		left = append(left, "the login of "+a+", which was changed there")
	}
	return left, err
}

func (c Client) guestCommand(sub, base, sha string) (string, error) {
	if !pathRE.MatchString(base) || !shaRE.MatchString(sha) || !idRE.MatchString(c.MeshShort) {
		return "", Errorf(CodeBootstrap, "refusing to build a remote command from unchecked values")
	}
	return fmt.Sprintf("exec %s/bin/%s/rsap guest %s --home %s/%s", base, sha, sub, base, c.MeshShort), nil
}

// Serve runs `rsap guest serve`, which reads one JSON request, starts the guest daemon and answers with one JSON
// line. The connection stays open for a request that needs more (a promotion); the caller closes it.
func (c Client) Serve(ctx context.Context, base, sha string, req, rep any) (net.Conn, *bufio.Reader, error) {
	remote, err := c.guestCommand("serve", base, sha)
	if err != nil {
		return nil, nil, err
	}
	conn, err := c.run(ctx, remote)
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	r := bufio.NewReaderSize(conn, maxLine)
	err = func() error {
		b, err := json.Marshal(req)
		if err != nil {
			return err
		}
		if _, err := conn.Write(append(b, '\n')); err != nil {
			return err
		}
		return ReadReply(r, rep)
	}()
	if err != nil {
		conn.Close()
		if ctx.Err() != nil {
			return nil, nil, Errorf(CodeBootstrap, "the guest on %s did not start in time", c.Host.Name)
		}
		return nil, nil, Errorf(CodeBootstrap, "the guest on %s did not start: %s", c.Host.Name, strings.TrimPrefix(err.Error(), "ssh: "))
	}
	return conn, r, nil
}

// ReadReply reads the next line that holds a JSON object: a login banner may come first.
func ReadReply(r *bufio.Reader, into any) error {
	for range 1000 {
		line, err := r.ReadSlice('\n')
		if err != nil {
			return err
		}
		if bytes.HasPrefix(line, []byte("{")) {
			return json.Unmarshal(line, into)
		}
	}
	return errors.New("no answer among what the login prints")
}

// Attached starts the line that `rsap guest attach` prints before the link's bytes. What a login shell printed before
// it is skipped; after it comes "ok" or why there is no guest.
const Attached = "@@attach="

// Attach connects to the guest's socket, starting the guest again if it has gone.
func (c Client) Attach(ctx context.Context, base, sha string) (net.Conn, error) {
	remote, err := c.guestCommand("attach", base, sha)
	if err != nil {
		return nil, err
	}
	conn, err := c.run(ctx, remote, "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3")
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	r := bufio.NewReaderSize(conn, maxLine)
	for range 1000 {
		line, err := r.ReadSlice('\n')
		if err != nil {
			conn.Close()
			if ctx.Err() != nil {
				err = Errorf(CodeUnreachable, "%s did not answer in time", c.Host.Name)
			}
			return nil, Classify(c.Host, err)
		}
		if why, ok := strings.CutPrefix(strings.TrimRight(string(line), "\r\n"), Attached); ok {
			if why != "ok" {
				conn.Close()
				return nil, Errorf(CodeBootstrap, "%s: %s", c.Host.Name, why)
			}
			return &buffered{conn, r}, nil
		}
	}
	conn.Close()
	return nil, Errorf(CodeBootstrap, "%s prints too much at login", c.Host.Name)
}

// buffered is a connection whose first bytes were read ahead.
type buffered struct {
	net.Conn
	r *bufio.Reader
}

func (b *buffered) Read(p []byte) (int, error) { return b.r.Read(p) }

// Checksum is the SHA-256 of a file in hex.
func Checksum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
