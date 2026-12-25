package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
)

// Onlybash uses the user's onlybash daemon, which gives every session a control socket. Its sessions answer RSAP's
// peer sockets with their own send_message tool.
type Onlybash struct{ Host }

func (o *Onlybash) Version(ctx context.Context) (string, error) { return o.version(ctx) }

func (o *Onlybash) json(ctx context.Context, dir string, out any, args ...string) error {
	s, err := o.run(ctx, dir, nil, args...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(s), out); err != nil {
		return fmt.Errorf("onlybash %s: unexpected output %q", args[0], oneLine(s, 200))
	}
	return nil
}

func (o *Onlybash) Start(ctx context.Context, s *Session, prompt string) error {
	args := []string{"--bg", "--json", "--name", s.Name}
	if s.Model != "" {
		args = append(args, "--model", s.Model)
	}
	if s.Mode != "" {
		args = append(args, "--permission-mode", s.Mode)
	}
	if strings.HasPrefix(prompt, "-") {
		prompt = " " + prompt // not a flag; onlybash does not take "--" as the end of the flags
	}
	var r struct {
		ID string `json:"session_id"`
	}
	if err := o.json(ctx, s.Cwd, &r, append(args, prompt)...); err != nil {
		if m := notTrustedRe.FindStringSubmatch(err.Error()); m != nil { // it names the repository, also for a worktree
			return errf("not_trusted", "onlybash asks once whether you trust %s: run `onlybash trust` in it, on this machine", m[1])
		}
		return err
	}
	if r.ID == "" {
		return errf("spawn_failed", "onlybash --bg did not name a session")
	}
	s.ID = r.ID
	if err := o.find(ctx, s); err != nil {
		_, _ = o.run(context.WithoutCancel(ctx), "", nil, "kill", s.ID)
		return err
	}
	return nil
}

// find asks for the session's socket and the agent its tasks are listed under.
func (o *Onlybash) find(ctx context.Context, s *Session) error {
	var l struct {
		Sockets []struct {
			ID     string `json:"session_id"`
			Socket string `json:"socket"`
		} `json:"sockets"`
	}
	if err := o.json(ctx, "", &l, "sockets", "--json"); err != nil {
		return err
	}
	for _, x := range l.Sockets {
		if x.ID == s.ID {
			s.Addr = strings.TrimPrefix(x.Socket, "uds:")
		}
	}
	if s.Addr == "" {
		return errf("spawn_failed", "onlybash opened no control socket for the session (ONLYBASH_CONTROL_SOCKETS=0?)")
	}
	if s.Owner == "" {
		var d struct {
			Agent string `json:"agent_id"`
		}
		if err := o.json(ctx, "", &d, "session", "get", "--json", s.ID); err != nil {
			return err
		}
		s.Owner = d.Agent
	}
	return nil
}

// Wake: a stopped session takes messages again as it is, but the daemon may not run or have moved its sockets.
func (o *Onlybash) Wake(ctx context.Context, s *Session) error { return o.find(ctx, s) }

type onlybashReply struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error"`
	Status string `json:"status"`
	State  string `json:"state"`
}

func (o *Onlybash) ask(ctx context.Context, socket string, req map[string]any) (r onlybashReply, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			err = fmt.Errorf("%w: %v", ErrGone, err)
		}
		return r, err
	}
	defer c.Close()
	t, _ := ctx.Deadline()
	_ = c.SetDeadline(t)
	b, _ := json.Marshal(req)
	if _, err := c.Write(append(b, '\n')); err != nil {
		return r, err
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return r, fmt.Errorf("onlybash did not answer: %w", err)
	}
	if err := json.Unmarshal(line, &r); err != nil {
		return r, err
	}
	if !r.OK {
		return r, errors.New("onlybash: " + r.Error)
	}
	return r, nil
}

func (o *Onlybash) Deliver(ctx context.Context, s *Session, m Message) (started bool, err error) {
	q := map[string]any{"op": "send", "message": m.Text}
	if m.From != "" {
		q["from"], q["reply_to"] = m.Name, m.From
	}
	r, err := o.ask(ctx, s.Addr, q)
	return r.Status == "started", err
}

func (o *Onlybash) Status(ctx context.Context, s *Session) (st Status, err error) {
	r, err := o.ask(ctx, s.Addr, map[string]any{"op": "status"})
	if err != nil || r.State != "busy" {
		return st, err
	}
	st.Busy = true
	ts, err := o.tasks(ctx, s)
	var running []string
	for _, t := range ts {
		switch t.State {
		case "WAITING_FOR_APPROVAL":
			st.Dialog = "permission prompt or question"
			return st, nil
		case "RUNNING":
			running = append(running, t.ID)
		}
	}
	if len(running) > 0 && o.queued(ctx, running) {
		st.Dialog = "permission request that onlybash does not show: press Esc in its terminal and ask again there (onlybash 0.8.174 and later show it)"
	}
	return st, err
}

// queued reports whether one of the tasks waits for an approval in onlybash's queue. A turn that a message started asks
// there, stays RUNNING, and no terminal shows it (before 0.8.174); only the daemon's API lists it. Any failure means no.
func (o *Onlybash) queued(ctx context.Context, tasks []string) bool {
	out, err := o.run(ctx, "", nil, "status")
	at, log := daemonURLRe.FindStringSubmatch(out), daemonLogRe.FindStringSubmatch(out)
	if err != nil || at == nil || log == nil {
		return false
	}
	key, err := os.ReadFile(filepath.Join(filepath.Dir(log[1]), "daemon", "control.key"))
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, at[1]+"/v1/approvals?state=pending", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(key)))
	r, err := loopback.Do(req)
	if err != nil {
		return false
	}
	defer r.Body.Close()
	var l struct {
		Approvals []struct {
			Task string `json:"task_id"`
		} `json:"approvals"`
	}
	if r.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&l) != nil {
		return false
	}
	for _, a := range l.Approvals {
		if slices.Contains(tasks, a.Task) {
			return true
		}
	}
	return false
}

// loopback takes no proxy from the environment and follows no redirect: the request carries the daemon's key.
var loopback = &http.Client{
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Trust answers onlybash's question about a repository for a directory that RSAP itself has made, as for Claude Code
// (P25-R6). Versions without the question refuse the command; if it is still open, Start says so.
func (o *Onlybash) Trust(ctx context.Context, dir string) {
	if _, err := o.run(ctx, "", nil, "trust", "--hash", "none", dir); err != nil {
		if m := trustHashRe.FindStringSubmatch(err.Error()); m != nil {
			_, _ = o.run(ctx, "", nil, "trust", "--hash", m[1], dir)
		}
	}
}

type onlybashTask struct {
	ID      string          `json:"task_id"`
	Session string          `json:"session_id"`
	State   string          `json:"state"`
	Error   string          `json:"error"`
	Result  json.RawMessage `json:"result"`
}

func (o *Onlybash) tasks(ctx context.Context, s *Session, more ...string) (out []onlybashTask, err error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var r struct {
		Tasks []onlybashTask `json:"tasks"`
	}
	err = o.json(ctx, "", &r, append([]string{"task", "list", "--json", "--agent", s.Owner, "--limit", "500"}, more...)...)
	for _, t := range r.Tasks {
		if t.Session == s.ID {
			out = append(out, t)
		}
	}
	return out, err
}

func (o *Onlybash) Turns(ctx context.Context, s *Session) (out []Turn, err error) {
	ts, err := o.tasks(ctx, s)
	for _, t := range ts {
		u := Turn{}
		switch t.State {
		case "COMPLETED":
			u.Done = true
		case "FAILED", "CANCELLED":
			u.Done, u.Failed = true, true
		}
		var text string
		if json.Unmarshal(t.Result, &text) != nil {
			var o struct {
				Output string `json:"output"`
			}
			_ = json.Unmarshal(t.Result, &o)
			text = o.Output
		}
		if u.Text = text; u.Failed && t.Error != "" {
			u.Text = t.Error
		} else if t.State == "CANCELLED" && text == "" {
			u.Text = "interrupted"
		}
		out = append(out, u)
	}
	return out, err
}

func (o *Onlybash) Stop(ctx context.Context, s *Session) error {
	_, err := o.run(ctx, "", nil, "kill", s.ID)
	return err
}

func (o *Onlybash) Attach(s *Session) (args, env []string) {
	return []string{o.Bin, "attach", s.ID}, nil
}

// recent is how long a session without a running turn counts as open: onlybash does not say whether a terminal shows it.
const recent = time.Hour

// List finds the sessions that somebody uses: those with a turn, and those with one in the last hour.
func (o *Onlybash) List(ctx context.Context) ([]Found, error) {
	if ok, err := o.up(ctx); !ok {
		return nil, err
	}
	var r struct {
		Sessions []struct {
			ID     string    `json:"session_id"`
			Title  string    `json:"title"`
			Status string    `json:"status"`
			Cwd    string    `json:"workspace"`
			Lease  time.Time `json:"lease_expiry"`
			Seen   time.Time `json:"updated_at"`
			Agent  string    `json:"agent_id"`
		} `json:"sessions"`
	}
	if err := o.json(ctx, "", &r, "session", "list", "--json"); err != nil {
		return nil, err
	}
	var l struct {
		Sockets []struct {
			ID     string `json:"session_id"`
			Socket string `json:"socket"`
			Open   bool   `json:"open"`
		} `json:"sockets"`
	}
	if err := o.json(ctx, "", &l, "sockets", "--json"); err != nil {
		return nil, err
	}
	at := map[string]string{}
	for _, x := range l.Sockets {
		if x.Open {
			at[x.ID] = strings.TrimPrefix(x.Socket, "uds:")
		}
	}
	var out []Found
	for _, x := range r.Sessions {
		if at[x.ID] != "" && (x.Lease.After(time.Now()) || time.Since(x.Seen) < recent) {
			out = append(out, Found{Session{Agent: "onlybash", ID: x.ID, Cwd: x.Cwd, Name: x.Title, Addr: at[x.ID], Owner: x.Agent}, x.Status == "running"})
		}
	}
	return out, nil
}

// up reports whether the daemon runs: asking it for a list would start it.
func (o *Onlybash) up(ctx context.Context) (bool, error) {
	s, err := o.run(ctx, "", nil, "status")
	return err == nil && daemonUpRe.MatchString(s), err
}

var (
	daemonUpRe   = lazyre.New(`(?m)^daemon:\s+running`)
	daemonURLRe  = lazyre.New(`(?m)^url:\s+(http://(?:127\.0\.0\.1|localhost|\[::1\]):\d+)/?\s*$`)
	daemonLogRe  = lazyre.New(`(?m)^log:\s+(/.*\S)\s*$`)
	notTrustedRe = lazyre.New(`you have not trusted "([^"]*)"`)
	trustHashRe  = lazyre.New(`the hash of these settings is (\S+)`)
)
