package agent

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Fdx runs each session as a process of its own (fdx-session), with a socket that takes JSON frames.
type Fdx struct{ Host }

type fdxConn struct {
	c net.Conn
	n int
}

func dialFdx(ctx context.Context, socket, role string) (*fdxConn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			err = fmt.Errorf("%w: %v", ErrGone, err)
		}
		return nil, err
	}
	if t, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(t)
	}
	k := &fdxConn{c: c}
	if err := k.call("system.hello", map[string]any{"client": "rsap", "role": role, "supported_versions": []int{1}}, nil); err != nil {
		c.Close()
		return nil, err
	}
	return k, nil
}

func (k *fdxConn) call(method string, payload map[string]any, out any) error {
	k.n++
	id := fmt.Sprintf("rsap-%d", k.n)
	b, err := json.Marshal(map[string]any{"version": 1, "type": "request", "request_id": id, "method": method, "payload": payload})
	if err != nil {
		return err
	}
	if _, err := k.c.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...)); err != nil {
		return err
	}
	for {
		var h [4]byte
		if _, err := io.ReadFull(k.c, h[:]); err != nil {
			return fmt.Errorf("fdx %s: %w", method, err)
		}
		n := binary.BigEndian.Uint32(h[:])
		if n > maxFrame {
			return errors.New("fdx: frame too long")
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(k.c, b); err != nil {
			return fmt.Errorf("fdx %s: %w", method, err)
		}
		var r struct {
			ID      string          `json:"request_id"`
			Success bool            `json:"success"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(b, &r) != nil || r.ID != id {
			continue // an event
		}
		if !r.Success {
			var e struct{ Error, Message string }
			_ = json.Unmarshal(r.Payload, &e)
			if e.Error == "forbidden" {
				return errf("busy", "a terminal is attached to this fdx session, and before 4.0.157 fdx lets only that one write to it: update fdx on that machine, stop the session and start it again")
			}
			return fmt.Errorf("fdx: %s: %s", e.Error, e.Message)
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(r.Payload, out)
	}
}

func (f *Fdx) on(ctx context.Context, s *Session, role string, fn func(k *fdxConn) error) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	k, err := dialFdx(ctx, s.Addr, role)
	if err != nil {
		return err
	}
	defer k.c.Close()
	return fn(k)
}

func (f *Fdx) Version(ctx context.Context) (string, error) { return f.version(ctx) }

// fdxAllow is what the modes mean as rules. An fdx session asks in every mode but plan, and it is the attached terminal that answers
// for the mode: without one nobody would. The session itself follows rules, after the user's own that deny or ask, and still asks
// before a destructive command. Since 4.0.158 the session answers for its mode itself, dontAsk too, which rules cannot say.
var fdxAllow = map[string][]string{
	"acceptEdits": {"Edit", "Write"},
	"auto":        {"Edit", "Write", "Bash", "Read", "WebFetch", "WebSearch", "Agent", "Task", "mcp__rsap__*"},
}

// env adds RSAP's MCP server through a settings file of the session, on top of the one the user names, if any.
func (f *Fdx) env(s *Session) ([]string, error) {
	set := map[string]any{}
	if p := getenv(f.Env, "FDX_SETTINGS"); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			_ = json.Unmarshal(b, &set)
		}
	}
	perm, _ := set["permissions"].(map[string]any)
	if perm == nil {
		perm = map[string]any{}
	}
	allow, _ := perm["allow"].([]any)
	for _, r := range fdxAllow[s.Mode] {
		allow = append(allow, r)
	}
	if len(f.MCP) > 0 {
		servers, _ := set["mcpServers"].(map[string]any)
		if servers == nil {
			servers = map[string]any{}
		}
		servers["rsap"] = map[string]any{"command": f.MCP[0], "args": f.MCP[1:],
			"env": map[string]string{"RSAP_AGENT_KEY": s.Key, "RSAP_HOME": getenv(f.Env, "RSAP_HOME")}}
		for _, t := range QuietTools {
			allow = append(allow, "mcp__rsap__"+t)
		}
		set["mcpServers"] = servers
	}
	if len(allow) > 0 {
		perm["allow"] = allow
		set["permissions"] = perm
	}
	path := filepath.Join(s.Dir, "settings.json")
	b, err := json.Marshal(set)
	if err == nil {
		err = os.WriteFile(path, b, 0o600)
	}
	env := []string{"FDX_SETTINGS=" + path, CallerEnv + "=key:" + s.Key}
	if s.Model != "" {
		env = append(env, "FDX_MODEL="+s.Model)
	}
	return env, err
}

// mode gives a session that has just started its permission mode. fdx reads FDX_PERMISSION_MODE only in its own terminal and in
// fdx -p, and a session does not keep its mode when it is started again.
func (f *Fdx) mode(ctx context.Context, s *Session) error {
	if s.Mode == "" {
		return nil
	}
	err := f.on(ctx, s, "controller", func(k *fdxConn) error {
		return k.call("session.set_mode", map[string]any{"mode": s.Mode}, nil)
	})
	if err != nil {
		return fmt.Errorf("fdx does not take the permission mode %s: %w", s.Mode, err)
	}
	return nil
}

func (f *Fdx) Start(ctx context.Context, s *Session, prompt string) error {
	env, err := f.env(s)
	if err != nil {
		return err
	}
	out, err := f.run(ctx, s.Cwd, env, "session", "create", "--project", s.Cwd, "--json")
	if err != nil {
		return err
	}
	var r struct {
		ID     string `json:"id"`
		Socket string `json:"socket"`
		PID    int    `json:"pid"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil || r.ID == "" || r.Socket == "" {
		return errf("spawn_failed", "fdx session create: unexpected output %q", oneLine(out, 200))
	}
	s.ID, s.Addr, s.PID, s.Began = r.ID, r.Socket, r.PID, began(r.PID)
	s.RunIn = filepath.Dir(filepath.Dir(r.Socket))
	if err := f.mode(ctx, s); err != nil {
		_ = f.Stop(context.WithoutCancel(ctx), s)
		return err
	}
	err = f.on(ctx, s, "controller", func(k *fdxConn) error {
		_ = k.call("session.rename", map[string]any{"name": s.Name}, nil) // only for its lists
		return k.call("agent.send_message", map[string]any{"text": prompt}, nil)
	})
	if err != nil {
		_ = f.Stop(context.WithoutCancel(ctx), s)
	}
	return err
}

// Wake starts the session's process again under the same ID, which gives it its conversation back. The command
// `fdx session restart` does the same, but only while the old process has not been stopped.
func (f *Fdx) Wake(ctx context.Context, s *Session) error {
	if f.on(ctx, s, "observer", func(*fdxConn) error { return nil }) == nil {
		return nil
	}
	bin, err := f.path()
	if err != nil {
		return err
	}
	if p, err := filepath.EvalSymlinks(bin); err == nil {
		bin = p
	}
	env, err := f.env(s)
	if err != nil {
		return err
	}
	log := filepath.Join(s.Dir, "log")
	s.PID, err = start(filepath.Join(filepath.Dir(bin), "fdx-session"), s.Cwd, log, with(f.Env, env...),
		[]string{"--id", s.ID, "--project", s.Cwd, "--runtime-dir", s.RunIn})
	if err != nil {
		return err
	}
	s.Began = began(s.PID)
	for {
		err := f.on(ctx, s, "observer", func(*fdxConn) error { return nil })
		if err == nil {
			if err := f.mode(ctx, s); err != nil {
				_ = f.Stop(context.WithoutCancel(ctx), s)
				return err
			}
			return nil
		}
		if !alive(s.PID, s.Began) {
			return fmt.Errorf("fdx-session ended: %s", tail(log))
		}
		if serr := sleep(ctx, 100*time.Millisecond); serr != nil {
			return fmt.Errorf("fdx-session does not answer: %w", err)
		}
	}
}

func (f *Fdx) Deliver(ctx context.Context, s *Session, m Message) (started bool, err error) {
	p := map[string]any{"text": m.Text}
	if m.From != "" {
		p["from"], p["reply_to"] = oneLine(m.Name, 200), m.From
		p["text"] = m.Text + "\n\n(Answer, if it asks for one, with the tool session_send of the MCP server rsap, to=\"" + m.From + "\".)"
	}
	err = f.on(ctx, s, "controller", func(k *fdxConn) error {
		var r struct {
			Queued bool `json:"queued"`
		}
		err := k.call("agent.send_message", p, &r)
		started = !r.Queued
		return err
	})
	return started, err
}

func (f *Fdx) Status(ctx context.Context, s *Session) (st Status, err error) {
	err = f.on(ctx, s, "observer", func(k *fdxConn) error {
		var r struct {
			Status string `json:"status"`
		}
		err := k.call("agent.get_status", map[string]any{}, &r)
		switch r.Status {
		case "Working":
			st.Busy = true
		case "Awaiting approval":
			st.Busy, st.Dialog = true, "permission prompt"
		}
		return err
	})
	return st, err
}

func (f *Fdx) Turns(ctx context.Context, s *Session) (out []Turn, err error) {
	type entry struct{ Type, Text, Detail, Status string }
	var h []entry
	var st struct {
		Status string `json:"status"`
		Error  string `json:"last_error"`
	}
	err = f.on(ctx, s, "observer", func(k *fdxConn) error {
		if err := k.call("agent.get_status", map[string]any{}, &st); err != nil {
			return err
		}
		return k.call("agent.get_history", map[string]any{}, &h)
	})
	if err != nil {
		return nil, err
	}
	// The history has no marks between turns. A user entry begins one, unless the turn before it has said nothing yet:
	// then it is a message that arrived during that turn.
	for _, e := range h {
		n := len(out)
		switch e.Type {
		case "user", "pasted":
			if n > 0 && out[n-1].Text == "" {
				continue
			}
			if n > 0 {
				out[n-1].Done = true
			}
			out = append(out, Turn{})
		case "agent":
			if n > 0 && strings.TrimSpace(e.Text) != "" {
				out[n-1].Text, out[n-1].Failed = e.Text, false
			}
		case "error":
			if n > 0 {
				out[n-1].Text, out[n-1].Failed = e.Text, true
			}
		case "activity":
			if n > 0 {
				r := map[string]string{"done": "ok", "failed": "error"}[e.Status]
				if r == "" {
					r = "running"
				}
				name, rest, _ := strings.Cut(e.Text, " ")
				out[n-1].Tools = append(out[n-1].Tools, Tool{name, rest, r})
			}
		}
	}
	if n := len(out); n > 0 {
		last := &out[n-1]
		switch st.Status {
		case "Working", "Awaiting approval":
		case "Failed":
			last.Done, last.Failed = true, true
			if st.Error != "" {
				last.Text = st.Error
			}
		case "Stopped":
			last.Done, last.Failed = true, true
			if last.Text == "" {
				last.Text = "interrupted"
			}
		default:
			last.Done = true
		}
	}
	return out, nil
}

// Stop interrupts the turn first: fdx-session would wait for its end.
func (f *Fdx) Stop(ctx context.Context, s *Session) error {
	_ = f.on(ctx, s, "controller", func(k *fdxConn) error { return k.call("agent.interrupt", map[string]any{}, nil) })
	if _, err := f.run(ctx, "", []string{"FDX_RUNTIME_DIR=" + s.RunIn}, "session", "stop", s.ID); err != nil && ctx.Err() != nil {
		return err
	}
	for i := 0; i < 50 && alive(s.PID, s.Began); i++ {
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	return end(ctx, s.PID, s.Began)
}

func (f *Fdx) Attach(s *Session) (args, env []string) {
	return []string{f.Bin, "session", "attach", s.ID}, []string{"FDX_RUNTIME_DIR=" + s.RunIn}
}

// List finds the sessions that run, by their sockets.
func (f *Fdx) List(ctx context.Context) ([]Found, error) {
	var dirs []string
	if d := getenv(f.Env, "FDX_RUNTIME_DIR"); d != "" {
		dirs = append(dirs, d)
	} else {
		if d := getenv(f.Env, "XDG_RUNTIME_DIR"); d != "" {
			dirs = append(dirs, filepath.Join(d, "fdx"))
		}
		dirs = append(dirs, fmt.Sprintf("/run/fdx/%d", os.Getuid()), fmt.Sprintf("/tmp/fdx-%d", os.Getuid()))
	}
	var out []Found
	for _, d := range dirs {
		socks, _ := filepath.Glob(filepath.Join(d, "sockets", "*.sock"))
		for _, p := range socks {
			if !mine(p) {
				continue
			}
			x := Found{Session: Session{Agent: "fdx", ID: strings.TrimSuffix(filepath.Base(p), ".sock"), Addr: p, RunIn: d}}
			err := f.on(ctx, &x.Session, "observer", func(k *fdxConn) error {
				var i struct {
					State   string `json:"state"`
					Project string `json:"project"`
					Task    string `json:"task"`
					PID     int    `json:"pid"`
				}
				err := k.call("session.info", map[string]any{}, &i)
				x.Cwd, x.Name, x.PID, x.Busy = i.Project, i.Task, i.PID, i.State == "RUNNING" || i.State == "APPROVAL"
				return err
			})
			if err == nil {
				out = append(out, x)
			}
		}
	}
	return out, nil
}
