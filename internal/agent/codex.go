package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Codex runs each session on an app-server of its own, so that a session can be stopped, and its MCP server known, by
// itself. A connection is made for every request: Codex keeps a thread and its turn when the client leaves.
type Codex struct{ Host }

type codexConn struct {
	w *ws
	n int
}

type codexError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *codexError) Error() string { return "Codex: " + e.Message }

func (c *Codex) dial(ctx context.Context, socket string) (*codexConn, error) {
	w, err := dialWS(ctx, socket)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("%w: %v", ErrGone, err)
		}
		return nil, err
	}
	k := &codexConn{w: w}
	err = k.call("initialize", map[string]any{"clientInfo": map[string]any{"name": "rsap", "title": "RSAP", "version": "1"}}, nil)
	if err == nil {
		err = w.send(map[string]any{"method": "initialized"})
	}
	if err != nil {
		w.close()
		return nil, err
	}
	return k, nil
}

// call sends a request and skips what is not its answer: notifications, and requests of the server, which ask for
// permissions. Those stay open for a person (P37-R8).
func (k *codexConn) call(method string, params, out any) error {
	k.n++
	if err := k.w.send(map[string]any{"id": k.n, "method": method, "params": params}); err != nil {
		return err
	}
	for {
		b, err := k.w.recv()
		if err != nil {
			return fmt.Errorf("codex %s: %w", method, err)
		}
		var r struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *codexError     `json:"error"`
		}
		if json.Unmarshal(b, &r) != nil || r.Method != "" || string(r.ID) != fmt.Sprint(k.n) {
			continue
		}
		if r.Error != nil {
			return r.Error
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(r.Result, out)
	}
}

type codexThread struct {
	ID     string `json:"id"`
	Parent string `json:"parentThreadId"`
	Hidden bool   `json:"ephemeral"`
	Cwd    string `json:"cwd"`
	Name   string `json:"name"`
	Status struct {
		Type  string   `json:"type"`
		Flags []string `json:"activeFlags"`
	} `json:"status"`
	Turns []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
		Items []codexItem `json:"items"`
	} `json:"turns"`
}

type codexItem struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Command   string          `json:"command"`
	Tool      string          `json:"tool"`
	Status    string          `json:"status"`
	Arguments json.RawMessage `json:"arguments"`
	ExitCode  *int            `json:"exitCode"`
	Error     json.RawMessage `json:"error"`
}

func (c *Codex) Version(ctx context.Context) (string, error) { return c.version(ctx) }

const codexCall = 20 * time.Second

// with runs f on a new connection.
func (c *Codex) on(ctx context.Context, s *Session, f func(k *codexConn) error) error {
	ctx, cancel := context.WithTimeout(ctx, codexCall)
	defer cancel()
	k, err := c.dial(ctx, s.Addr)
	if err != nil {
		return err
	}
	defer k.w.close()
	return f(k)
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) } // a TOML basic string too

func (c *Codex) serve(ctx context.Context, s *Session) error {
	bin, err := c.path()
	if err != nil {
		return err
	}
	s.Addr = filepath.Join(s.Dir, "s")
	_ = os.Remove(s.Addr) // of an earlier process; Codex refuses to replace it
	args := []string{"app-server", "--listen", "unix://" + s.Addr}
	if len(c.MCP) > 0 {
		var a []string
		for _, x := range c.MCP[1:] {
			a = append(a, quote(x))
		}
		args = append(args, "-c", "mcp_servers.rsap.command="+quote(c.MCP[0]), "-c", "mcp_servers.rsap.args=["+strings.Join(a, ",")+"]",
			"-c", `mcp_servers.rsap.env_vars=["RSAP_HOME","RSAP_AGENT_KEY"]`, "-c", "mcp_servers.rsap.tool_timeout_sec=600")
		for _, t := range QuietTools {
			args = append(args, "-c", "mcp_servers.rsap.tools."+t+`.approval_mode="approve"`)
		}
	}
	log := filepath.Join(s.Dir, "log")
	if s.PID, err = start(bin, s.Cwd, log, with(c.Env, "RSAP_AGENT_KEY="+s.Key, CallerEnv+"=key:"+s.Key), args); err != nil {
		return err
	}
	s.Began = began(s.PID)
	for {
		k, err := c.dial(ctx, s.Addr)
		if err == nil {
			k.w.close()
			return nil
		}
		if !alive(s.PID, s.Began) {
			return errf("spawn_failed", "codex app-server ended: %s", tail(log))
		}
		if serr := sleep(ctx, 100*time.Millisecond); serr != nil {
			_ = end(context.WithoutCancel(ctx), s.PID, s.Began)
			return fmt.Errorf("codex app-server does not answer: %w", err)
		}
	}
}

func (c *Codex) options(s *Session) map[string]any {
	p := map[string]any{"cwd": s.Cwd}
	if s.Model != "" {
		p["model"] = s.Model
	}
	switch s.Mode {
	case "plan":
		p["sandbox"], p["approvalPolicy"] = "read-only", "on-request"
	case "auto":
		p["sandbox"], p["approvalPolicy"] = "workspace-write", "on-request"
	}
	return p
}

func (c *Codex) Start(ctx context.Context, s *Session, prompt string) error {
	if err := c.serve(ctx, s); err != nil {
		return err
	}
	return c.on(ctx, s, func(k *codexConn) error {
		var r struct {
			Thread codexThread `json:"thread"`
			Model  string      `json:"model"`
		}
		if err := k.call("thread/start", c.options(s), &r); err != nil {
			return err
		}
		s.ID, s.Model = r.Thread.ID, r.Model
		_ = k.call("thread/name/set", map[string]any{"threadId": s.ID, "name": s.Name}, nil) // only for its lists
		return k.turn(s.ID, prompt)
	})
}

func (k *codexConn) turn(thread, text string) error {
	return k.call("turn/start", map[string]any{"threadId": thread, "input": codexText(text)}, nil)
}

func codexText(s string) []any { return []any{map[string]any{"type": "text", "text": s}} }

func (c *Codex) Wake(ctx context.Context, s *Session) error {
	if s.Dir != "" && !alive(s.PID, s.Began) { // one that its user opened is on Codex's own server
		if err := c.serve(ctx, s); err != nil {
			return err
		}
	}
	return c.on(ctx, s, func(k *codexConn) error { return c.resume(k, s) })
}

func (c *Codex) resume(k *codexConn, s *Session) error {
	p := c.options(s)
	p["threadId"], p["excludeTurns"] = s.ID, true
	return k.call("thread/resume", p, nil)
}

func (c *Codex) read(k *codexConn, s *Session, turns bool) (t codexThread, err error) {
	var r struct {
		Thread codexThread `json:"thread"`
	}
	err = k.call("thread/read", map[string]any{"threadId": s.ID, "includeTurns": turns}, &r)
	return r.Thread, err
}

func (c *Codex) Deliver(ctx context.Context, s *Session, m Message) (started bool, err error) {
	err = c.on(ctx, s, func(k *codexConn) error {
		t, err := c.read(k, s, true)
		if err != nil {
			return err
		}
		text := Envelope(m)
		if n := len(t.Turns); n > 0 && t.Turns[n-1].Status == "inProgress" && t.Status.Type != "notLoaded" {
			if k.call("turn/steer", map[string]any{"threadId": s.ID, "expectedTurnId": t.Turns[n-1].ID, "input": codexText(text)}, nil) == nil {
				return nil
			} // it has just ended
		}
		started = true
		err = k.turn(s.ID, text)
		var ce *codexError
		if errors.As(err, &ce) && strings.Contains(ce.Message, "not found") { // Codex puts away threads that nobody watches
			if err = c.resume(k, s); err == nil {
				err = k.turn(s.ID, text)
			}
		}
		return err
	})
	return started, err
}

func (c *Codex) Status(ctx context.Context, s *Session) (st Status, err error) {
	err = c.on(ctx, s, func(k *codexConn) error {
		t, err := c.read(k, s, false)
		st = codexStatus(t)
		return err
	})
	return st, err
}

func codexStatus(t codexThread) (st Status) {
	st.Busy = t.Status.Type == "active"
	for _, f := range t.Status.Flags {
		switch f {
		case "waitingOnApproval":
			st.Dialog = "permission prompt"
		case "waitingOnUserInput":
			st.Dialog = "question"
		}
	}
	return st
}

func (c *Codex) Turns(ctx context.Context, s *Session) (out []Turn, err error) {
	err = c.on(ctx, s, func(k *codexConn) error {
		t, err := c.read(k, s, true)
		for _, x := range t.Turns {
			u := Turn{Done: x.Status != "inProgress", Failed: x.Status == "failed" || x.Status == "interrupted"}
			for _, i := range x.Items {
				i.add(&u)
			}
			switch {
			case x.Error != nil && x.Error.Message != "":
				u.Text = x.Error.Message
			case x.Status == "interrupted" && u.Text == "":
				u.Text = "interrupted"
			}
			out = append(out, u)
		}
		return err
	})
	return out, err
}

func (i codexItem) add(u *Turn) {
	t := Tool{Result: "ok"}
	switch i.Type {
	case "agentMessage":
		u.Text = i.Text
		return
	case "commandExecution":
		t.Name, t.Input = "shell", i.Command
	case "mcpToolCall", "dynamicToolCall":
		t.Name, t.Input = i.Tool, string(i.Arguments)
	case "fileChange":
		t.Name = "edit"
	default:
		return
	}
	if i.Status == "inProgress" {
		t.Result = "running"
	} else if i.Status == "failed" || i.Status == "declined" || i.ExitCode != nil && *i.ExitCode != 0 {
		t.Result = "error"
	}
	u.Tools = append(u.Tools, t)
}

func (c *Codex) Stop(ctx context.Context, s *Session) error {
	_ = c.on(ctx, s, func(k *codexConn) error { // so that the thread's record says how its turn ended
		t, err := c.read(k, s, true)
		if n := len(t.Turns); err == nil && n > 0 && t.Turns[n-1].Status == "inProgress" {
			_ = k.call("turn/interrupt", map[string]any{"threadId": s.ID, "turnId": t.Turns[n-1].ID}, nil)
		}
		return nil
	})
	return end(ctx, s.PID, s.Began)
}

func (c *Codex) Attach(s *Session) (args, env []string) {
	return []string{c.Bin, "--remote", "unix://" + s.Addr, "resume", s.ID}, nil
}

// List finds the threads open on the app-server that the user's own Codex runs, if it does.
func (c *Codex) List(ctx context.Context) ([]Found, error) {
	home := getenv(c.Env, "CODEX_HOME")
	if home == "" {
		home = filepath.Join(getenv(c.Env, "HOME"), ".codex")
	}
	s := &Session{Addr: filepath.Join(home, "app-server-control", "app-server-control.sock")}
	if !mine(s.Addr) {
		return nil, nil
	}
	var out []Found
	err := c.on(ctx, s, func(k *codexConn) error {
		var l struct {
			Data []string `json:"data"`
		}
		if err := k.call("thread/loaded/list", map[string]any{}, &l); err != nil {
			return err
		}
		for _, id := range l.Data {
			t, err := c.read(k, &Session{ID: id}, false)
			if err != nil || t.Parent != "" || t.Hidden {
				continue // not a session of its own
			}
			out = append(out, Found{Session{Agent: "codex", ID: id, Cwd: t.Cwd, Name: t.Name, Addr: s.Addr}, codexStatus(t).Busy})
		}
		return nil
	})
	if errors.Is(err, ErrGone) {
		return nil, nil
	}
	return out, err
}

// mine reports whether path is a socket of this user, following links (Codex keeps its sockets elsewhere).
func mine(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
