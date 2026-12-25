// Command fakeagent stands in for codex, fdx (with fdx-session), onlybash and opencode in tests: it is linked under each
// of those names and speaks as much of that program's interface as package agent uses. There is no model. The last line
// of a prompt that begins with one of these words says what the turn does:
//
//	SAY x           answers x
//	SLEEP n [SAY x] waits n seconds first
//	FAIL x          fails with x
//	ASK             stops at a question for permission
//	RUN cmd         runs cmd in a shell and answers RESULT with what it prints
//	MODE            answers the permission mode that a client has set (fdx)
//	HANG            stops the whole program, which answers nothing any more
//	CALL tool json  calls a tool of the MCP server it was given and answers RESULT with what it returns
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	args := os.Args[1:]
	if len(args) == 1 && args[0] == "--version" {
		v := map[string]string{"codex": "codex-cli 0.180.0", "fdx": "fdx 4.0.121", "onlybash": "onlybash 0.8.137", "opencode": "1.19.6"}[name()]
		if o := os.Getenv("FAKE_VERSION_" + strings.ToUpper(name())); o != "" {
			v = o
		}
		fmt.Println(v)
		return
	}
	switch name() {
	case "codex":
		codex(args)
	case "fdx":
		fdx(args)
	case "fdx-session":
		fdxSession(args)
	case "onlybash":
		onlybash(args)
	case "opencode":
		opencode()
	default:
		die("link fakeagent as codex, fdx, fdx-session, onlybash or opencode")
	}
}

func name() string { return filepath.Base(os.Args[0]) }

func die(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...); os.Exit(1) }

func must(err error) {
	if err != nil {
		die("%v", err)
	}
}

func id() string { b := make([]byte, 8); _, _ = rand.Read(b); return hex.EncodeToString(b) }

func home() string {
	d := filepath.Join(os.Getenv("HOME"), ".fake-"+strings.TrimSuffix(name(), "-session"))
	must(os.MkdirAll(d, 0o700))
	return d
}

func flagOf(args []string, k string) string {
	for i := range args[:max(0, len(args)-1)] {
		if args[i] == k {
			return args[i+1]
		}
	}
	return ""
}

func jsonOut(v any) { b, _ := json.Marshal(v); fmt.Println(string(b)) }

// --- a conversation ---------------------------------------------------------------------

type tool struct {
	Name, Result string
	Input        json.RawMessage
}

type turn struct {
	User, Text, State string // running, asks, done, failed, cut or lost
	Tools             []tool
	At                time.Time
}

type conv struct {
	ID, Cwd, Name string
	Parent        string `json:",omitempty"`
	Turns         []turn

	mu    sync.Mutex
	more  []string // arrived during the turn
	stop  chan struct{}
	mcp   []string
	env   []string
	mode  string                                               // fdx: as a client set it
	held  bool                                                 // fdx: a terminal is attached
	tools func(name string, in json.RawMessage) (string, bool) // before mcp
}

func load(id string) *conv {
	c := &conv{ID: id}
	if b, err := os.ReadFile(filepath.Join(home(), id+".json")); err == nil {
		must(json.Unmarshal(b, c))
		if name() != "onlybash" && c.open() { // the program was killed during the turn
			c.Turns[len(c.Turns)-1].State = "lost"
		}
	}
	return c
}

func (c *conv) save() {
	b, _ := json.Marshal(c)
	p := filepath.Join(home(), c.ID+".json")
	must(os.WriteFile(p+".new", b, 0o600))
	must(os.Rename(p+".new", p))
}

func (c *conv) open() bool {
	n := len(c.Turns)
	return n > 0 && (c.Turns[n-1].State == "running" || c.Turns[n-1].State == "asks")
}

// send begins a turn, or gives the running one another message.
func (c *conv) send(text string) (started bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open() {
		c.more = append(c.more, text)
		return false
	}
	c.stop = make(chan struct{})
	c.Turns = append(c.Turns, turn{User: text, State: "running", At: time.Now()})
	c.save()
	go c.run(text, c.stop)
	return true
}

func (c *conv) interrupt() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open() {
		c.Turns[len(c.Turns)-1].State = "cut"
		c.more = nil
		close(c.stop)
		c.save()
	}
}

func (c *conv) set(f func(t *turn)) (open bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.open() {
		return false
	}
	f(&c.Turns[len(c.Turns)-1])
	c.save()
	return true
}

var order = regexp.MustCompile(`(?m)^(?:SLEEP (\d+) ?)?(SAY|FAIL|ASK|CALL|RUN|HANG|MODE)? ?(.*)$`)

func (c *conv) run(text string, stop chan struct{}) {
	for {
		var m []string
		for _, x := range order.FindAllStringSubmatch(text, -1) {
			if x[1] != "" || x[2] != "" {
				m = x
			}
		}
		say, state := "OK", "done"
		if m != nil {
			n, _ := strconv.Atoi(m[1])
			select {
			case <-time.After(time.Duration(n) * time.Second):
			case <-stop:
				return
			}
			switch m[2] {
			case "SAY":
				say = m[3]
			case "MODE":
				c.mu.Lock()
				say = c.mode
				c.mu.Unlock()
			case "FAIL":
				say, state = m[3], "failed"
			case "RUN":
				cmd := exec.Command("/bin/sh", "-c", m[3])
				cmd.Dir, cmd.Env = c.Cwd, append(os.Environ(), c.env...)
				out, _ := cmd.CombinedOutput()
				say = "RESULT " + strings.Join(strings.Fields(string(out)), " ")
			case "HANG":
				time.Sleep(200 * time.Millisecond) // the message is answered
				_ = syscall.Kill(os.Getpid(), syscall.SIGSTOP)
			case "ASK":
				c.set(func(t *turn) { t.State = "asks" })
				<-stop
				return
			case "CALL":
				tn, in, _ := strings.Cut(m[3], " ")
				c.set(func(t *turn) { t.Tools = append(t.Tools, tool{tn, "running", json.RawMessage(in)}) })
				out, ok := c.call(tn, json.RawMessage(in))
				say = "RESULT " + out
				c.set(func(t *turn) { t.Tools[len(t.Tools)-1].Result = map[bool]string{true: "ok", false: "error"}[ok] })
			}
		}
		c.mu.Lock()
		if !c.open() {
			c.mu.Unlock()
			return
		}
		t := &c.Turns[len(c.Turns)-1]
		t.Text = say
		if len(c.more) == 0 {
			t.State = state
			c.save()
			c.mu.Unlock()
			return
		}
		text, c.more = c.more[0], c.more[1:]
		c.mu.Unlock()
	}
}

func (c *conv) call(tn string, in json.RawMessage) (string, bool) {
	if c.tools != nil {
		if out, ok := c.tools(tn, in); ok {
			return out, true
		}
	}
	if len(c.mcp) == 0 {
		return "no MCP server", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.mcp[0], c.mcp[1:]...)
	cmd.Env, cmd.Dir, cmd.Stderr = append(os.Environ(), c.env...), c.Cwd, os.Stderr
	w, _ := cmd.StdinPipe()
	r, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		return err.Error(), false
	}
	defer func() { w.Close(); _ = cmd.Wait() }()
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`+"\n")
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":%s}}`+"\n", tn, in)
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		var a struct {
			ID     int
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
			Error *struct{ Message string }
		}
		if json.Unmarshal(sc.Bytes(), &a) != nil || a.ID != 2 {
			continue
		}
		if a.Error != nil {
			return a.Error.Message, false
		}
		return a.Result.Content[0].Text, !a.Result.IsError
	}
	return "the MCP server ended", false
}

// --- codex -------------------------------------------------------------------------------

func codex(args []string) {
	addr := strings.TrimPrefix(flagOf(args, "--listen"), "unix://")
	live := map[string]*conv{}
	if len(args) == 1 && args[0] == "terminal" { // Codex runs the sessions of its terminal on a server at this address
		dir := filepath.Join(os.Getenv("HOME"), ".codex", "app-server-control")
		must(os.MkdirAll(dir, 0o700))
		addr = filepath.Join(dir, "app-server-control.sock")
		cwd, _ := os.Getwd()
		for _, x := range []string{"", "a parent"} {
			c := &conv{ID: id(), Cwd: cwd, Name: "mine", Parent: x}
			live[c.ID] = c
			c.send("SAY hello")
		}
	} else if len(args) == 0 || args[0] != "app-server" || addr == "" {
		die("fake codex: unsupported arguments %q", args)
	}
	var mcp []string
	for i := range args {
		if v, ok := strings.CutPrefix(args[i], "mcp_servers.rsap.command="); ok {
			x := ""
			must(json.Unmarshal([]byte(v), &x))
			mcp = append([]string{x}, mcp...)
		} else if v, ok := strings.CutPrefix(args[i], "mcp_servers.rsap.args="); ok {
			var x []string
			must(json.Unmarshal([]byte(v), &x))
			mcp = append(mcp, x...)
		}
	}
	var mu sync.Mutex
	ln, err := net.Listen("unix", addr)
	must(err)
	for {
		c, err := ln.Accept()
		must(err)
		go codexConn(c, func(method string, p map[string]any) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			tid, _ := p["threadId"].(string)
			t := live[tid]
			switch method {
			case "initialize":
				return map[string]any{}, nil
			case "thread/start":
				t = &conv{ID: id(), Cwd: p["cwd"].(string)}
				t.mcp = mcp
				live[t.ID] = t
				t.save()
				return map[string]any{"thread": map[string]any{"id": t.ID}, "model": "fake-model"}, nil
			case "thread/resume":
				if t == nil {
					t = load(tid)
					t.mcp = mcp
					live[tid] = t
				}
				return map[string]any{}, nil
			case "thread/loaded/list":
				ids := []string{}
				for k := range live {
					ids = append(ids, k)
				}
				return map[string]any{"data": ids}, nil
			}
			if t == nil {
				return nil, errors.New("thread not found: " + tid)
			}
			switch method {
			case "thread/name/set":
				t.Name = p["name"].(string)
				return map[string]any{}, nil
			case "turn/start", "turn/steer":
				text := p["input"].([]any)[0].(map[string]any)["text"].(string)
				if method == "turn/steer" && !t.isOpen() {
					return nil, errors.New("no active turn")
				}
				t.send(text)
				return map[string]any{}, nil
			case "turn/interrupt":
				t.interrupt()
				return map[string]any{}, nil
			case "thread/read":
				return map[string]any{"thread": t.codex()}, nil
			}
			return nil, errors.New("unknown method " + method)
		})
	}
}

func (c *conv) isOpen() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.open() }

func (c *conv) codex() any {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := map[string]any{"type": "idle"}
	if c.open() {
		st["type"] = "active"
		if c.Turns[len(c.Turns)-1].State == "asks" {
			st["activeFlags"] = []string{"waitingOnApproval"}
		}
	}
	ts := []any{}
	for i, t := range c.Turns {
		items := []any{}
		for _, x := range t.Tools {
			items = append(items, map[string]any{"type": "mcpToolCall", "tool": x.Name, "arguments": x.Input, "status": map[string]string{"running": "inProgress", "ok": "completed", "error": "failed"}[x.Result]})
		}
		if t.Text != "" && t.State != "failed" {
			items = append(items, map[string]any{"type": "agentMessage", "text": t.Text})
		}
		o := map[string]any{"id": fmt.Sprint("t", i), "items": items,
			"status": map[string]string{"running": "inProgress", "asks": "inProgress", "done": "completed", "failed": "failed", "cut": "interrupted", "lost": "interrupted"}[t.State]}
		if t.State == "failed" {
			o["error"] = map[string]any{"message": t.Text}
		}
		ts = append(ts, o)
	}
	return map[string]any{"id": c.ID, "cwd": c.Cwd, "name": c.Name, "status": st, "turns": ts, "parentThreadId": c.Parent}
}

// codexConn is the server side of a WebSocket.
func codexConn(c net.Conn, handle func(string, map[string]any) (any, error)) {
	defer c.Close()
	r := bufio.NewReader(c)
	q, err := http.ReadRequest(r)
	if err != nil {
		return
	}
	h := sha1.Sum([]byte(q.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	fmt.Fprintf(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(h[:]))
	write := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = c.Write(append(binary.BigEndian.AppendUint64([]byte{0x81, 127}, uint64(len(b))), b...))
	}
	for {
		var h [2]byte
		if _, err := io.ReadFull(r, h[:]); err != nil || h[0]&15 == 8 {
			return
		}
		n := uint64(h[1] & 127)
		if n == 126 {
			var b [2]byte
			_, _ = io.ReadFull(r, b[:])
			n = uint64(binary.BigEndian.Uint16(b[:]))
		} else if n == 127 {
			var b [8]byte
			_, _ = io.ReadFull(r, b[:])
			n = binary.BigEndian.Uint64(b[:])
		}
		b := make([]byte, n+4)
		if _, err := io.ReadFull(r, b); err != nil {
			return
		}
		mask, b := b[:4], b[4:]
		for i := range b {
			b[i] ^= mask[i&3]
		}
		var m struct {
			ID     json.RawMessage
			Method string
			Params map[string]any
		}
		if json.Unmarshal(b, &m) != nil || m.ID == nil {
			continue
		}
		write(map[string]any{"method": "some/notification", "params": map[string]any{}})
		if out, err := handle(m.Method, m.Params); err != nil {
			write(map[string]any{"id": m.ID, "error": map[string]any{"code": -32600, "message": err.Error()}})
		} else {
			write(map[string]any{"id": m.ID, "result": out})
		}
	}
}

// --- fdx ---------------------------------------------------------------------------------

func fdxDir() string {
	if d := os.Getenv("FDX_RUNTIME_DIR"); d != "" {
		return d
	}
	return filepath.Join(home(), "run")
}

func fdx(args []string) {
	switch {
	case len(args) > 2 && args[0] == "session" && args[1] == "create":
		sid := id()[:8]
		sock := filepath.Join(fdxDir(), "sockets", sid+".sock")
		must(os.MkdirAll(filepath.Dir(sock), 0o700))
		self, err := exec.LookPath(os.Args[0])
		must(err)
		cmd := exec.Command(filepath.Join(filepath.Dir(self), "fdx-session"), "--id", sid, "--project", flagOf(args, "--project"), "--runtime-dir", fdxDir())
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		must(cmd.Start())
		for i := 0; ; i++ {
			if _, err := os.Stat(sock); err == nil {
				break
			}
			if i > 100 {
				die("fdx-session did not start")
			}
			time.Sleep(20 * time.Millisecond)
		}
		jsonOut(map[string]any{"id": sid, "socket": sock, "pid": cmd.Process.Pid})
	case len(args) == 3 && args[0] == "session" && args[1] == "stop":
		c, err := net.Dial("unix", filepath.Join(fdxDir(), "sockets", args[2]+".sock"))
		must(err)
		writeFrame(c, map[string]any{"version": 1, "type": "request", "request_id": "1", "method": "system.shutdown"})
		_, _ = io.Copy(io.Discard, c)
	default:
		die("fake fdx: unsupported arguments %q", args)
	}
}

func writeFrame(w io.Writer, v any) {
	b, _ := json.Marshal(v)
	_, _ = w.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...))
}

func fdxSession(args []string) {
	c := load(flagOf(args, "--id"))
	c.Cwd = flagOf(args, "--project")
	var set struct {
		Servers map[string]struct {
			Command string
			Args    []string
			Env     map[string]string
		} `json:"mcpServers"`
	}
	if b, err := os.ReadFile(os.Getenv("FDX_SETTINGS")); err == nil {
		must(json.Unmarshal(b, &set))
		s := set.Servers["rsap"]
		if s.Command != "" {
			c.mcp = append([]string{s.Command}, s.Args...)
		}
		for k, v := range s.Env {
			c.env = append(c.env, k+"="+v)
		}
	}
	sock := filepath.Join(flagOf(args, "--runtime-dir"), "sockets", c.ID+".sock")
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	must(err)
	for {
		k, err := ln.Accept()
		must(err)
		go func() {
			defer k.Close()
			for {
				var h [4]byte
				if _, err := io.ReadFull(k, h[:]); err != nil {
					return
				}
				b := make([]byte, binary.BigEndian.Uint32(h[:]))
				if _, err := io.ReadFull(k, b); err != nil {
					return
				}
				var q struct {
					ID      string `json:"request_id"`
					Method  string
					Payload struct {
						Text, From, Name, Mode string
						ReplyTo                string `json:"reply_to"`
						Client                 string
					}
				}
				must(json.Unmarshal(b, &q))
				var out any = map[string]any{}
				if q.Method == "system.hello" && q.Payload.Client == "terminal" {
					c.mu.Lock()
					c.held = true
					c.mu.Unlock()
				}
				c.mu.Lock()
				held := c.held
				c.mu.Unlock()
				if held && (q.Method == "session.set_mode" || q.Method == "agent.send_message" && q.Payload.From == "") {
					writeFrame(k, map[string]any{"version": 1, "type": "response", "request_id": q.ID, "success": false,
						"payload": map[string]any{"error": "forbidden", "message": "method requires the controller role"}})
					continue
				}
				switch q.Method {
				case "session.set_mode":
					c.mu.Lock()
					c.mode = q.Payload.Mode
					c.mu.Unlock()
				case "session.rename":
					c.Name = q.Payload.Name
				case "agent.send_message":
					out = map[string]any{"queued": !c.send(q.Payload.Text)}
				case "agent.interrupt":
					c.interrupt()
				case "agent.get_status", "session.info":
					out = c.fdxStatus()
				case "agent.get_history":
					out = c.fdxHistory()
				case "system.shutdown":
					os.Remove(sock)
					os.Exit(0)
				}
				writeFrame(k, map[string]any{"version": 1, "type": "event", "event": "something"})
				writeFrame(k, map[string]any{"version": 1, "type": "response", "request_id": q.ID, "success": true, "payload": out})
			}
		}()
	}
}

func (c *conv) fdxStatus() any {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, e := "Idle", ""
	if n := len(c.Turns); n > 0 {
		st = map[string]string{"running": "Working", "asks": "Awaiting approval", "done": "Completed", "failed": "Failed", "cut": "Stopped", "lost": "Idle"}[c.Turns[n-1].State]
		if st == "Failed" {
			e = c.Turns[n-1].Text
		}
	}
	return map[string]any{"status": st, "last_error": e, "state": map[bool]string{true: "RUNNING", false: "READY"}[c.open()], "project": c.Cwd, "task": c.Name, "pid": os.Getpid()}
}

func (c *conv) fdxHistory() any {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []any{}
	for _, t := range c.Turns {
		out = append(out, map[string]any{"type": "user", "text": t.User})
		for _, x := range t.Tools {
			out = append(out, map[string]any{"type": "activity", "text": x.Name + " " + string(x.Input), "status": map[string]string{"ok": "done", "error": "failed"}[x.Result]})
		}
		if t.Text != "" {
			out = append(out, map[string]any{"type": map[bool]string{true: "error", false: "agent"}[t.State == "failed"], "text": t.Text})
		} else if t.State == "cut" {
			out = append(out, map[string]any{"type": "agent", "text": "interrupted"})
		}
	}
	return out
}

// --- onlybash ----------------------------------------------------------------------------

func onlybashSock(id string) string {
	d := os.Getenv("ONLYBASH_SOCKET_DIR")
	if d == "" {
		d = filepath.Join(home(), "run")
	}
	must(os.MkdirAll(d, 0o700))
	return filepath.Join(d, id+".sock")
}

func onlybashAsk(sock string, q map[string]any) (r map[string]any) {
	c, err := net.Dial("unix", sock)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	defer c.Close()
	b, _ := json.Marshal(q)
	_, _ = c.Write(append(b, '\n'))
	_ = json.NewDecoder(c).Decode(&r)
	return r
}

func onlybash(args []string) {
	convs := func() (out []*conv) {
		fs, _ := filepath.Glob(filepath.Join(home(), "*.json"))
		for _, f := range fs {
			out = append(out, load(strings.TrimSuffix(filepath.Base(f), ".json")))
		}
		return out
	}
	at := func(i int) string {
		if i < len(args) {
			return args[i]
		}
		return ""
	}
	switch at(0) + " " + at(1) {
	case "status ":
		n := 0
		for _, c := range convs() {
			if onlybashAsk(onlybashSock(c.ID), map[string]any{"op": "ping"})["ok"] == true {
				n++
			}
		}
		fmt.Println(map[bool]string{true: "daemon:  running", false: "daemon: not running"}[n > 0])
		return
	case "sockets --json":
		l := []any{}
		for _, c := range convs() {
			l = append(l, map[string]any{"session_id": c.ID, "socket": "uds:" + onlybashSock(c.ID), "open": onlybashAsk(onlybashSock(c.ID), map[string]any{"op": "ping"})["ok"]})
		}
		jsonOut(map[string]any{"sockets": l})
		return
	case "session get":
		jsonOut(map[string]any{"session_id": at(3), "agent_id": "agt_" + at(3)})
		return
	case "session list":
		l := []any{}
		for _, c := range convs() {
			l = append(l, map[string]any{"session_id": c.ID, "agent_id": "agt_" + c.ID, "title": c.Name, "workspace": c.Cwd, "updated_at": time.Now(),
				"status": map[bool]string{true: "running", false: "stopped"}[c.open()]})
		}
		jsonOut(map[string]any{"sessions": l})
		return
	case "task list":
		c := load(strings.TrimPrefix(flagOf(args, "--agent"), "agt_"))
		l := []any{}
		for _, t := range c.Turns {
			st := map[string]string{"running": "RUNNING", "asks": "WAITING_FOR_APPROVAL", "done": "COMPLETED", "failed": "FAILED", "cut": "CANCELLED"}[t.State]
			if want := flagOf(args, "--state"); want != "" && want != st {
				continue
			}
			x := map[string]any{"session_id": c.ID, "state": st}
			if t.State == "failed" {
				x["error"] = t.Text
			} else if t.State == "done" {
				x["result"] = t.Text
			}
			l = append(l, x)
		}
		jsonOut(map[string]any{"tasks": l})
		return
	}
	switch at(0) {
	case "kill":
		if r := onlybashAsk(onlybashSock(at(1)), map[string]any{"op": "interrupt"}); r["ok"] != true {
			die("%v", r["error"])
		}
	case "trust": // 0.8.169: --hash HASH FOLDER
		if at(2) != "sha256:f" {
			die("onlybash trust: not trusted: the hash of these settings is sha256:f")
		}
		must(os.WriteFile(filepath.Join(home(), "trusted"), []byte(at(3)), 0o600))
	case "--bg":
		if cwd, _ := os.Getwd(); exec.Command("git", "-C", cwd, "rev-parse").Run() == nil {
			if b, _ := os.ReadFile(filepath.Join(home(), "trusted")); string(b) != cwd {
				die("onlybash: not started: you have not trusted %q, and there is no terminal to ask on", cwd)
			}
		}
		c := &conv{ID: "ses_" + id(), Name: flagOf(args, "--name")}
		c.Cwd, _ = os.Getwd()
		c.save()
		self, err := exec.LookPath(os.Args[0])
		must(err)
		cmd := exec.Command(self, "__session", c.ID, args[len(args)-1])
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		must(cmd.Start())
		for i := 0; i < 100; i++ {
			if _, err := os.Stat(onlybashSock(c.ID)); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		jsonOut(map[string]any{"name": c.Name, "session_id": c.ID})
	case "__session":
		onlybashSession(load(at(1)), at(2))
	default:
		die("fake onlybash: unsupported arguments %q", args)
	}
}

func onlybashSession(c *conv, prompt string) {
	sock := onlybashSock(c.ID)
	c.tools = func(tn string, in json.RawMessage) (string, bool) {
		var a struct{ To, Message string }
		if tn != "send_message" || json.Unmarshal(in, &a) != nil {
			return "", false
		}
		r := onlybashAsk(strings.TrimPrefix(a.To, "uds:"), map[string]any{"op": "send", "from": fmt.Sprintf("session %q", c.Name), "reply_to": "uds:" + sock, "message": a.Message})
		b, _ := json.Marshal(r)
		return string(b), true
	}
	ln, err := net.Listen("unix", sock)
	must(err)
	c.send(prompt)
	for {
		k, err := ln.Accept()
		must(err)
		go func() {
			defer k.Close()
			line, err := bufio.NewReader(k).ReadBytes('\n')
			if err != nil {
				return
			}
			var q struct {
				Op, Message, From string
				ReplyTo           string `json:"reply_to"`
			}
			must(json.Unmarshal(line, &q))
			r := map[string]any{"ok": true, "session_id": c.ID}
			switch q.Op {
			case "status":
				r["state"] = map[bool]string{true: "busy", false: "idle"}[c.isOpen()]
			case "send":
				text := q.Message
				if q.ReplyTo != "" {
					text = fmt.Sprintf("<cross-session-message from=%q from-name=%q>\n%s\n</cross-session-message>", q.ReplyTo, q.From, q.Message)
				}
				r["status"] = map[bool]string{true: "started", false: "queued"}[c.send(text)]
			case "interrupt":
				c.interrupt()
			}
			b, _ := json.Marshal(r)
			_, _ = k.Write(append(b, '\n'))
		}()
	}
}

// --- opencode ----------------------------------------------------------------------------

func opencode() {
	port := flagOf(os.Args, "--port") // without "serve": the terminal, with a session
	if len(os.Args) < 2 || os.Args[1] != "serve" && port == "" {
		die("fake opencode: unsupported arguments %q", os.Args[1:])
	}
	var set struct {
		MCP map[string]struct {
			Command     []string
			Environment map[string]string
		} `json:"mcp"`
	}
	_ = json.Unmarshal([]byte(os.Getenv("OPENCODE_CONFIG_CONTENT")), &set)
	var mu sync.Mutex
	live := map[string]*conv{}
	get := func(id string) *conv {
		mu.Lock()
		defer mu.Unlock()
		if live[id] == nil {
			c := load(id)
			c.mcp = set.MCP["rsap"].Command
			for k, v := range set.MCP["rsap"].Environment {
				c.env = append(c.env, k+"="+v)
			}
			live[id] = c
		}
		return live[id]
	}
	asking := func(w http.ResponseWriter, r *http.Request) {
		out := []any{}
		mu.Lock()
		defer mu.Unlock()
		for _, c := range live {
			c.mu.Lock()
			if c.open() && c.Turns[len(c.Turns)-1].State == "asks" {
				out = append(out, map[string]any{"sessionID": c.ID})
			}
			c.mu.Unlock()
		}
		_ = json.NewEncoder(w).Encode(out)
	}
	m := http.NewServeMux()
	cwd, _ := os.Getwd()
	if os.Args[1] != "serve" {
		c := get("ses_" + id())
		c.Name, c.Cwd = "mine", cwd
		c.save()
		c.send("SAY hello")
	}
	info := func(c *conv) any {
		c.mu.Lock()
		defer c.mu.Unlock()
		return map[string]any{"id": c.ID, "directory": c.Cwd, "title": c.Name, "agent": "plan", "model": map[string]any{"id": "m", "providerID": "p"},
			"time": map[string]any{"created": c.Turns[0].At.UnixMilli(), "updated": c.Turns[len(c.Turns)-1].At.UnixMilli()}}
	}
	m.HandleFunc("GET /path", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"directory": cwd})
	})
	m.HandleFunc("GET /session", func(w http.ResponseWriter, r *http.Request) {
		out := []any{map[string]any{"id": "ses_old", "directory": cwd, "time": map[string]any{"updated": 1}},
			map[string]any{"id": "ses_child", "parentID": "x", "directory": cwd, "time": map[string]any{"updated": time.Now().UnixMilli()}}}
		mu.Lock()
		defer mu.Unlock()
		for _, c := range live {
			out = append(out, info(c))
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	m.HandleFunc("GET /session/{id}", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(info(get(r.PathValue("id"))))
	})
	m.HandleFunc("POST /session", func(w http.ResponseWriter, r *http.Request) {
		var q struct{ Title string }
		_ = json.NewDecoder(r.Body).Decode(&q)
		c := get("ses_" + id())
		c.Name, c.Cwd = q.Title, r.URL.Query().Get("directory")
		c.save()
		_ = json.NewEncoder(w).Encode(map[string]any{"id": c.ID})
	})
	m.HandleFunc("POST /session/{id}/prompt_async", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Agent string
			Model struct{ ModelID string }
			Parts []struct{ Text string }
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		if os.Args[1] != "serve" && (q.Agent != "plan" || q.Model.ModelID != "m") {
			http.Error(w, "the session's agent and model were changed", http.StatusBadRequest)
			return
		}
		get(r.PathValue("id")).send(q.Parts[0].Text)
		w.WriteHeader(http.StatusNoContent)
	})
	m.HandleFunc("POST /session/{id}/abort", func(w http.ResponseWriter, r *http.Request) {
		get(r.PathValue("id")).interrupt()
		fmt.Fprint(w, "true")
	})
	m.HandleFunc("GET /session/status", func(w http.ResponseWriter, r *http.Request) {
		out := map[string]any{}
		mu.Lock()
		defer mu.Unlock()
		for _, c := range live {
			if c.isOpen() {
				out[c.ID] = map[string]any{"type": "busy"}
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	m.HandleFunc("GET /session/{id}/message", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(get(r.PathValue("id")).opencode())
	})
	m.HandleFunc("GET /permission", asking)
	m.HandleFunc("GET /question", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "[]") })
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	must(err)
	fmt.Printf("opencode server listening on http://%s\n", ln.Addr())
	must(http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, p, _ := r.BasicAuth(); p != os.Getenv("OPENCODE_SERVER_PASSWORD") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		m.ServeHTTP(w, r)
	})))
}

func (c *conv) opencode() any {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []any{}
	for _, t := range c.Turns {
		at := map[string]any{"created": t.At.UnixMilli()}
		out = append(out, map[string]any{"info": map[string]any{"role": "user", "time": at}, "parts": []any{map[string]any{"type": "text", "text": t.User}}})
		parts := []any{}
		for _, x := range t.Tools {
			parts = append(parts, map[string]any{"type": "tool", "tool": "rsap_" + x.Name, "state": map[string]any{"status": map[string]string{"running": "running", "ok": "completed", "error": "error"}[x.Result], "input": x.Input}})
		}
		if t.Text != "" && t.State != "failed" {
			parts = append(parts, map[string]any{"type": "text", "text": t.Text})
		}
		info := map[string]any{"role": "assistant", "time": at}
		if t.State == "failed" {
			info["error"] = map[string]any{"name": "APIError", "data": map[string]any{"message": t.Text}}
		} else if t.State == "cut" {
			info["error"] = map[string]any{"name": "MessageAbortedError"}
		}
		out = append(out, map[string]any{"info": info, "parts": parts})
	}
	return out
}
