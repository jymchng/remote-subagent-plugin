package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
)

// OpenCode runs all its sessions on one `opencode serve` on the loopback address: a server takes several hundred
// megabytes. The password is random and is kept in a file that only the user can read.
type OpenCode struct {
	Host
	Key string // of the server's MCP client; see Caller

	mu sync.Mutex
}

type openServer struct {
	PID      int    `json:"pid"`
	Began    string `json:"began"`
	URL      string `json:"url"`
	User     string `json:"-"` // "" for opencode
	Password string `json:"password"`
}

func (o *OpenCode) file() string { return filepath.Join(o.Dir, "server.json") }

func (o *OpenCode) server() (sv openServer, err error) {
	b, err := os.ReadFile(o.file())
	if err == nil {
		err = json.Unmarshal(b, &sv)
	}
	if err != nil || !alive(sv.PID, sv.Began) {
		return sv, fmt.Errorf("%w: opencode serve does not run", ErrGone)
	}
	return sv, nil
}

// of is the server that s runs on.
func (o *OpenCode) of(s *Session) (openServer, error) {
	if s.Addr == "" {
		return o.server()
	}
	if !alive(s.PID, s.Began) { // the port may be somebody else's by now
		return openServer{}, fmt.Errorf("%w: its OpenCode has ended", ErrGone)
	}
	return openServer{PID: s.PID, Began: s.Began, URL: s.Addr, User: s.login[0], Password: s.login[1]}, nil
}

func (o *OpenCode) Version(ctx context.Context) (string, error) { return o.version(ctx) }

var listenRe = lazyre.New(`listening on (http://127\.0\.0\.1:\d+)`)

// config is what the user has in OPENCODE_CONFIG_CONTENT with RSAP's MCP server added.
func (o *OpenCode) config() string {
	set := map[string]any{}
	_ = json.Unmarshal([]byte(getenv(o.Env, "OPENCODE_CONFIG_CONTENT")), &set)
	if len(o.MCP) > 0 {
		mcp, _ := set["mcp"].(map[string]any)
		if mcp == nil {
			mcp = map[string]any{}
		}
		mcp["rsap"] = map[string]any{"type": "local", "command": o.MCP, "enabled": true, "timeout": 600000,
			"environment": map[string]string{"RSAP_AGENT_KEY": o.Key, "RSAP_HOME": getenv(o.Env, "RSAP_HOME")}}
		set["mcp"] = mcp
	}
	b, _ := json.Marshal(set)
	return string(b)
}

// serve returns the running server, or starts one.
func (o *OpenCode) serve(ctx context.Context) (sv openServer, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if sv, err = o.server(); err == nil {
		return sv, nil
	}
	bin, err := o.path()
	if err != nil {
		return sv, err
	}
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return sv, err
	}
	log := filepath.Join(o.Dir, "server.log")
	sv = openServer{Password: Secret()}
	env := with(o.Env, CallerEnv+"=key:"+o.Key, "OPENCODE_SERVER_PASSWORD="+sv.Password, "OPENCODE_SERVER_USERNAME=opencode", "OPENCODE_CONFIG_CONTENT="+o.config())
	if sv.PID, err = start(bin, o.Dir, log, env, []string{"serve", "--hostname", "127.0.0.1", "--port", "0"}); err != nil {
		return sv, err
	}
	sv.Began = began(sv.PID)
	for sv.URL == "" {
		b, _ := os.ReadFile(log)
		if m := listenRe.FindStringSubmatch(string(b)); m != nil {
			sv.URL = m[1]
			break
		}
		if !alive(sv.PID, sv.Began) {
			return sv, errf("spawn_failed", "opencode serve ended: %s", tail(log))
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			_ = end(context.WithoutCancel(ctx), sv.PID, sv.Began)
			return sv, fmt.Errorf("opencode serve does not answer: %w", err)
		}
	}
	b, _ := json.Marshal(sv)
	if err := os.WriteFile(o.file(), b, 0o600); err != nil {
		_ = end(context.WithoutCancel(ctx), sv.PID, sv.Began)
		return sv, err
	}
	return sv, nil
}

// Close stops the server, when no session needs it.
func (o *OpenCode) Close(ctx context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	sv, err := o.server()
	if err != nil {
		return nil
	}
	_ = os.Remove(o.file())
	return end(ctx, sv.PID, sv.Began)
}

var openClient = &http.Client{Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 4, IdleConnTimeout: 30 * time.Second}}

func (sv openServer) call(ctx context.Context, method, path, dir string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, sv.URL+path+"?directory="+url.QueryEscape(dir), body)
	if err != nil {
		return err
	}
	if sv.Password != "" {
		user := sv.User
		if user == "" {
			user = "opencode"
		}
		req.SetBasicAuth(user, sv.Password)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := openClient.Do(req)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) {
			return fmt.Errorf("%w: %v", ErrGone, err)
		}
		return fmt.Errorf("opencode: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxFrame))
	if err != nil {
		return fmt.Errorf("opencode: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("opencode %s: %s: %s", path, resp.Status, oneLine(string(b), 300))
	}
	if out == nil || len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, out)
}

func (o *OpenCode) model(s *Session) (map[string]string, error) {
	if s.Model == "" {
		return nil, nil
	}
	p, m, ok := strings.Cut(s.Model, "/")
	if !ok || p == "" || m == "" {
		return nil, errf("model_rejected", "OpenCode wants a model as provider/model, such as anthropic/claude-sonnet-5-6, not %q (`opencode models` lists them)", s.Model)
	}
	return map[string]string{"providerID": p, "modelID": m}, nil
}

func (o *OpenCode) Start(ctx context.Context, s *Session, prompt string) error {
	if _, err := o.model(s); err != nil {
		return err
	}
	sv, err := o.serve(ctx)
	if err != nil {
		return err
	}
	var r struct {
		ID string `json:"id"`
	}
	if err := sv.call(ctx, "POST", "/session", s.Cwd, map[string]any{"title": s.Name}, &r); err != nil {
		return err
	}
	s.ID = r.ID
	_, err = o.Deliver(ctx, s, Message{Text: prompt})
	return err
}

func (o *OpenCode) Wake(ctx context.Context, s *Session) error {
	if s.Addr != "" {
		_, err := o.of(s)
		return err
	}
	_, err := o.serve(ctx)
	return err
}

func (o *OpenCode) Deliver(ctx context.Context, s *Session, m Message) (started bool, err error) {
	sv, err := o.of(s)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	st, err := o.Status(ctx, s)
	if err != nil {
		return false, err
	}
	p := map[string]any{"parts": []any{map[string]any{"type": "text", "text": Envelope(m)}}}
	if model, _ := o.model(s); model != nil {
		p["model"] = model
	}
	if s.Addr != "" { // without them OpenCode would take its defaults, and leave the plan mode the user is in
		var now struct {
			Agent string `json:"agent"`
			Model struct {
				ID       string `json:"id"`
				Provider string `json:"providerID"`
			} `json:"model"`
		}
		if err := sv.call(ctx, "GET", "/session/"+s.ID, s.Cwd, nil, &now); err != nil {
			return false, err
		}
		if now.Agent != "" {
			p["agent"] = now.Agent
		}
		if now.Model.ID != "" {
			p["model"] = map[string]string{"providerID": now.Model.Provider, "modelID": now.Model.ID}
		}
	}
	switch {
	case s.Mode == "plan":
		p["agent"] = "plan"
	case s.Role != "":
		p["agent"] = s.Role
	}
	// Always a new turn in OpenCode's own count, also when the run that goes on takes the message up.
	return !st.Busy, sv.call(ctx, "POST", "/session/"+s.ID+"/prompt_async", s.Cwd, p, nil)
}

func (o *OpenCode) Status(ctx context.Context, s *Session) (st Status, err error) {
	sv, err := o.of(s)
	if err != nil {
		return st, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var all map[string]struct {
		Type string `json:"type"`
	}
	if err := sv.call(ctx, "GET", "/session/status", s.Cwd, nil, &all); err != nil {
		return st, err
	}
	if x, ok := all[s.ID]; !ok || x.Type == "idle" {
		return st, nil
	}
	st.Busy = true
	for path, what := range map[string]string{"/permission": "permission prompt", "/question": "question"} {
		var open []struct {
			Session string `json:"sessionID"`
		}
		if err := sv.call(ctx, "GET", path, s.Cwd, nil, &open); err != nil {
			return st, err
		}
		for _, x := range open {
			if x.Session == s.ID {
				st.Dialog = what
			}
		}
	}
	return st, nil
}

type openMessage struct {
	Info struct {
		Role string `json:"role"`
		Time struct {
			Created   int64 `json:"created"`
			Completed int64 `json:"completed"`
		} `json:"time"`
		Error *struct {
			Name string `json:"name"`
			Data struct {
				Message string `json:"message"`
			} `json:"data"`
		} `json:"error"`
	} `json:"info"`
	Parts []struct {
		Type  string `json:"type"`
		Text  string `json:"text"`
		Tool  string `json:"tool"`
		State struct {
			Status string          `json:"status"`
			Input  json.RawMessage `json:"input"`
		} `json:"state"`
	} `json:"parts"`
}

func (o *OpenCode) messages(ctx context.Context, s *Session) (ms []openMessage, err error) {
	sv, err := o.of(s)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return ms, sv.call(ctx, "GET", "/session/"+s.ID+"/message", s.Cwd, nil, &ms)
}

func (o *OpenCode) Turns(ctx context.Context, s *Session) (out []Turn, err error) {
	st, err := o.Status(ctx, s) // before the messages: a turn that ends in between shows as open, not as cut short
	if err != nil {
		return nil, err
	}
	ms, err := o.messages(ctx, s)
	if err != nil {
		return nil, err
	}
	var last openMessage
	for _, m := range ms {
		n := len(out)
		if m.Info.Role == "user" {
			if n > 0 && last.Info.Role == "user" {
				continue // two messages that one answer follows
			}
			if n > 0 {
				out[n-1].Done = true
			}
			out, last = append(out, Turn{}), m
			continue
		}
		last = m
		if n == 0 {
			continue
		}
		t := &out[n-1]
		for _, p := range m.Parts {
			switch p.Type {
			case "text":
				if strings.TrimSpace(p.Text) != "" {
					t.Text = p.Text
				}
			case "tool":
				r := map[string]string{"completed": "ok", "error": "error"}[p.State.Status]
				if r == "" {
					r = "running"
				}
				t.Tools = append(t.Tools, Tool{p.Tool, string(p.State.Input), r})
			}
		}
		if e := m.Info.Error; e != nil {
			t.Failed = true
			if t.Text = e.Data.Message; e.Name == "MessageAbortedError" {
				t.Text = "interrupted"
			}
		}
	}
	if n := len(out); n > 0 && !st.Busy {
		t := &out[n-1]
		switch age := time.Since(time.UnixMilli(last.Info.Time.Created)); {
		case last.Info.Role != "user":
			t.Done = true
		case age > 15*time.Second: // it answers nothing when, for example, the model does not exist
			t.Done, t.Failed, t.Text = true, true, "OpenCode did not answer: does the model exist? See ~/.local/share/opencode/log"
		}
	}
	return out, nil
}

// Stop ends the turn. The server goes on for other sessions; Close ends it.
func (o *OpenCode) Stop(ctx context.Context, s *Session) error {
	sv, err := o.of(s)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return sv.call(ctx, "POST", "/session/"+s.ID+"/abort", s.Cwd, map[string]any{}, nil)
}

func (o *OpenCode) Attach(s *Session) (args, env []string) {
	sv, err := o.of(s)
	if err != nil {
		return []string{o.Bin, "--session", s.ID}, nil
	}
	args = []string{o.Bin, "attach", sv.URL, "--dir", s.Cwd, "--session", s.ID}
	if sv.Password != "" {
		env = append(env, "OPENCODE_SERVER_PASSWORD="+sv.Password)
	}
	if sv.User != "" {
		env = append(env, "OPENCODE_SERVER_USERNAME="+sv.User)
	}
	return args, env
}

// Caller finds the session with a call of this tool and input in progress. OpenCode does not tell an MCP server which
// session calls it, but its own record of the sessions does.
func (o *OpenCode) Caller(ctx context.Context, tool string, input []byte, live []*Session) (*Session, error) {
	var want any
	if err := json.Unmarshal(input, &want); err != nil {
		return nil, err
	}
	for try := 0; try < 15; try++ {
		var found *Session
		for _, s := range live {
			if st, err := o.Status(ctx, s); err != nil || !st.Busy {
				continue
			}
			ms, err := o.messages(ctx, s)
			if err != nil || len(ms) == 0 {
				continue
			}
			for _, p := range ms[len(ms)-1].Parts {
				var have any
				if p.Type != "tool" || p.Tool != "rsap_"+tool || p.State.Status != "running" || json.Unmarshal(p.State.Input, &have) != nil || !reflect.DeepEqual(have, want) {
					continue
				}
				if found != nil && found != s {
					return nil, errf("caller_unknown", "two sessions make the same call at this moment: try again")
				}
				found = s
			}
		}
		if found != nil {
			return found, nil
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil { // the record may be a moment late
			return nil, err
		}
	}
	return nil, errf("caller_unknown", "OpenCode does not show which session makes this call")
}
