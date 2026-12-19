package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
	"github.com/jymchng/remote-subagent-plugin/internal/router"
	"github.com/jymchng/remote-subagent-plugin/internal/wire"
)

// `rsap doctor --wire` is the canary for PRD-08 and PRD-10: it checks the formats RSAP
// shares with Claude Code without a daemon and without a model. A Claude upgrade that
// changes a format shows up here as a WARN naming the field and the version.

// maxWireSessionFile bounds how much of one session file is read.
const maxWireSessionFile = 64 << 10

// wireSessionFileRe is the only session file name this check opens. The sibling
// "<pid>.<64 hex>.key" files hold secrets and do not match.
var wireSessionFileRe = lazyre.New(`^([0-9]{1,10})\.json$`)

// claudeHomeDir is RSAP_CLAUDE_HOME or ~/.claude.
func claudeHomeDir() (string, error) {
	if h := setting("claude.home"); h != "" {
		return h, nil
	}
	u, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(u, ".claude"), nil
}

// sessionField is one field discovery relies on and the JSON types it may have.
type sessionField struct {
	name  string
	kinds string // any of: s string, n number
}

// The fields internal/discover reads from <pid>.json (procStart is a string in 2.1.336
// but discovery also accepts a number).
var sessionFields = []sessionField{
	{"pid", "n"}, {"sessionId", "s"}, {"cwd", "s"}, {"procStart", "sn"},
	{"kind", "s"}, {"messagingSocketPath", "s"}, {"version", "s"}, {"status", "s"},
}

func jsonKind(raw json.RawMessage) string {
	s := bytes.TrimSpace(raw)
	if len(s) == 0 {
		return "missing"
	}
	switch s[0] {
	case '"':
		return "string"
	case 'n':
		return "null"
	case '{':
		return "object"
	case '[':
		return "array"
	case 't', 'f':
		return "boolean"
	}
	return "number"
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// checkWire runs the three wire self-tests. It never touches RSAP_HOME.
func checkWire() []doctorCheck {
	var out []doctorCheck
	out = append(out, checkWireSessions()...)
	out = append(out, checkWireLine()...)
	c := checkClaude()
	c.Name = "wire claude version"
	out = append(out, c)
	return out
}

// checkWireSessions validates every live <ClaudeHome>/sessions/<pid>.json (read only).
func checkWireSessions() []doctorCheck {
	const name = "wire session files"
	home, err := claudeHomeDir()
	if err != nil {
		return []doctorCheck{{Name: name, Level: levelWarn, Detail: "cannot find the home directory: " + err.Error(), Fix: "set RSAP_CLAUDE_HOME"}}
	}
	dir := filepath.Join(home, "sessions")
	ents, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return []doctorCheck{{Name: name, Level: levelWarn, Detail: dir + " does not exist: no session file format to verify",
			Fix: "run `claude` once, or set RSAP_CLAUDE_HOME if Claude's home is elsewhere"}}
	}
	if err != nil {
		return []doctorCheck{{Name: name, Level: levelWarn, Detail: fmt.Sprintf("cannot read %s: %v", dir, err),
			Fix: "fix its permissions: discovery cannot see foreground sessions without it"}}
	}
	var out []doctorCheck
	good, stale := 0, 0
	versions := map[string]bool{}
	for _, e := range ents {
		m := wireSessionFileRe.FindStringSubmatch(e.Name())
		if m == nil || e.IsDir() {
			continue // includes *.key files: never opened
		}
		pid, _ := strconv.Atoi(m[1])
		if !pidAlive(pid) {
			stale++
			continue
		}
		cname := "wire session " + m[1]
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			out = append(out, doctorCheck{Name: cname, Level: levelWarn, Detail: "cannot open: " + err.Error(), Fix: "check permissions of " + dir})
			continue
		}
		b, err := io.ReadAll(io.LimitReader(f, maxWireSessionFile))
		f.Close()
		if err != nil {
			out = append(out, doctorCheck{Name: cname, Level: levelWarn, Detail: "cannot read: " + err.Error()})
			continue
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(b, &doc); err != nil {
			out = append(out, doctorCheck{Name: cname, Level: levelWarn, Detail: "not a JSON object: " + err.Error(),
				Fix: "this Claude Code version may have changed the session file format; see internal/discover/golden/README.md"})
			continue
		}
		ver := "unknown"
		if v, ok := doc["version"]; ok && jsonKind(v) == "string" {
			var s string
			if json.Unmarshal(v, &s) == nil && s != "" {
				ver = s
			}
		}
		var probs []string
		for _, f := range sessionFields {
			raw, ok := doc[f.name]
			k := jsonKind(raw)
			if !ok || k == "null" {
				probs = append(probs, f.name+" missing")
				continue
			}
			okKind := (k == "string" && strings.Contains(f.kinds, "s")) || (k == "number" && strings.Contains(f.kinds, "n"))
			if !okKind {
				probs = append(probs, fmt.Sprintf("%s is a %s, want %s", f.name, k, kindWord(f.kinds)))
			}
		}
		if raw, ok := doc["pid"]; ok {
			var n int
			if json.Unmarshal(raw, &n) == nil && n != pid {
				probs = append(probs, fmt.Sprintf("pid %d does not match file name %d", n, pid))
			}
		}
		if len(probs) > 0 {
			out = append(out, doctorCheck{Name: cname, Level: levelWarn,
				Detail: fmt.Sprintf("%s (written by Claude Code %s): %s", e.Name(), ver, strings.Join(probs, "; ")),
				Fix:    "discovery will skip or misread this session; if Claude Code was upgraded, check it against RSAP's tested range and internal/discover/golden/README.md"})
			continue
		}
		good++
		versions[ver] = true
	}
	var vs []string
	for v := range versions {
		vs = append(vs, v)
	}
	sort.Strings(vs)
	summary := fmt.Sprintf("%d live session file(s) in %s have all %d fields", good, dir, len(sessionFields))
	if len(vs) > 0 {
		summary += " (Claude Code " + strings.Join(vs, ", ") + ")"
	}
	if stale > 0 {
		summary += fmt.Sprintf("; %d stale file(s) of dead processes skipped", stale)
	}
	if good == 0 && len(out) == 0 {
		summary = fmt.Sprintf("no live session files in %s to inspect", dir)
		if stale > 0 {
			summary += fmt.Sprintf(" (%d stale)", stale)
		}
	}
	if good > 0 || len(out) == 0 {
		out = append([]doctorCheck{{Name: name, Level: levelOK, Detail: summary}}, out...)
	}
	return out
}

func kindWord(k string) string {
	switch k {
	case "s":
		return "string"
	case "n":
		return "number"
	}
	return "string or number"
}

const (
	wireTagOpen  = "\x3ccross-session-message"
	wireTagClose = "\x3c/cross-session-message>"
)

// wireLine builds a cross-session line the way Claude Code writes one.
func wireLine(topFrom, tagFrom, name, body string) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(wireTagOpen + ` from="` + tagFrom + `" from-name="` + name + `">` + body + wireTagClose)
	return []byte(`{"msgV":1,"msg_id":"0190a1b2-0000-7000-8000-0000000000d0","type":"user","priority":"next","from":"` +
		topFrom + `","message":{"role":"user","content":` + string(bytes.TrimSpace(buf.Bytes())) + `}}`)
}

func wireFail(name, detail string) doctorCheck {
	return doctorCheck{Name: name, Level: levelFail, Detail: detail,
		Fix: "the Go wire format code no longer matches the documented cross-session line; reinstall rsap or report a bug (internal/wire, PRD-08)"}
}

// checkWireLine round-trips a synthetic line through internal/wire and the router.
func checkWireLine() []doctorCheck {
	dir, err := os.MkdirTemp("/tmp", "rsapw")
	if err != nil {
		dir, err = os.MkdirTemp("", "rsapw")
	}
	if err != nil {
		return []doctorCheck{wireFail("wire roundtrip", "cannot create a temp dir: "+err.Error())}
	}
	defer os.RemoveAll(dir)

	body := "hello \"quoted\" line1\nline2 h\u00e9llo \u65e5\u672c\u8a9e \\ and from=\"x\" from-name=\"y\""
	senderSock := "uds:" + filepath.Join(dir, "sender.sock")
	in := wireLine(senderSock, senderSock, "builder", body)

	var out []doctorCheck
	// (1) Parse.
	m, err := wire.Parse(in)
	switch {
	case err != nil:
		return append(out, wireFail("wire parse", err.Error()))
	case m.From != senderSock || m.TagFrom != senderSock || m.FromName != "builder" || m.Body != body || !m.Tagged || m.Type != "user" || m.MsgID == "":
		return append(out, wireFail("wire parse", fmt.Sprintf("Parse returned %+v", m)))
	}
	out = append(out, doctorCheck{Name: "wire parse", Level: levelOK, Detail: "from, from-name, msg_id and body are read from a cross-session line"})

	// (2) RewriteFrom then Parse.
	newFrom := "uds:" + filepath.Join(dir, "peers", "doctor-aaaaaaaa.sock")
	rw, err := wire.RewriteFrom(in, newFrom, "alice")
	if err != nil {
		return append(out, wireFail("wire rewrite", err.Error()))
	}
	m2, err := wire.Parse(rw)
	if err != nil || m2.From != newFrom || m2.TagFrom != newFrom || m2.FromName != "alice" || m2.Body != body || m2.MsgID != m.MsgID {
		return append(out, wireFail("wire rewrite", fmt.Sprintf("after RewriteFrom: %+v (%v)", m2, err)))
	}
	keep, err := wire.RewriteFrom(in, newFrom, "")
	if m3, perr := wire.Parse(keep); err != nil || perr != nil || m3.FromName != "builder" || m3.From != newFrom {
		return append(out, wireFail("wire rewrite", "an empty new name must leave from-name alone"))
	}
	forged := bytes.Replace(in, []byte(`"type":"user"`), []byte(`"from":"uds:/evil.sock","type":"user"`), 1)
	if fr, err := wire.RewriteFrom(forged, newFrom, "alice"); err != nil || bytes.Contains(fr, []byte("/evil.sock")) {
		return append(out, wireFail("wire rewrite", "a duplicate top-level from survived RewriteFrom"))
	}
	out = append(out, doctorCheck{Name: "wire rewrite", Level: levelOK, Detail: "RewriteFrom changes from and from-name and keeps the body byte for byte"})

	// (3) The real router, an in-memory registry and a throwaway socket.
	out = append(out, checkWireRouter(dir, body))
	return out
}

func checkWireRouter(dir, body string) doctorCheck {
	const name = "wire router"
	reg := registry.New("doctor")
	mk := func(short, alias, sock string) entity.Entity {
		id, _ := entity.MakeID("doctor", short)
		return entity.Entity{ID: id, Machine: "doctor", Alias: alias, Role: entity.RoleBG, Status: entity.StatusIdle, Socket: sock}
	}
	sender := mk("aaaaaaaa", "wire-a", filepath.Join(dir, "a.sock"))
	dest := mk("bbbbbbbb", "wire-b", filepath.Join(dir, "b.sock"))
	for _, e := range []entity.Entity{sender, dest} {
		if err := reg.Put(e); err != nil {
			return wireFail(name, "registry: "+err.Error())
		}
	}
	ln, err := net.Listen("unix", dest.Socket)
	if err != nil {
		return wireFail(name, "cannot listen on a temp socket: "+err.Error())
	}
	defer ln.Close()
	got := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- nil
			return
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		b, _ := io.ReadAll(io.LimitReader(c, 1<<20))
		got <- bytes.TrimSpace(b)
	}()

	peer := func(e entity.Entity) string { return filepath.Join(dir, "peers", e.ID.FileSafe()+".sock") }
	r := router.New(router.Config{Registry: reg, Machine: "doctor", PeerSocketFor: peer, Rate: -1,
		DeliverTimeout: 3 * time.Second, SendTimeout: time.Second})
	defer r.Close()

	in := wireLine("uds:"+sender.Socket, "uds:"+sender.Socket, "ignored", body)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var res router.Result
	if err := json.Unmarshal(r.Handle(ctx, string(dest.ID), in), &res); err != nil {
		return wireFail(name, "router answered with a line that is not JSON: "+err.Error())
	}
	if res.Result != router.Delivered {
		return wireFail(name, fmt.Sprintf("router result %q: %s", res.Result, res.Detail))
	}
	var line []byte
	select {
	case line = <-got:
	case <-time.After(5 * time.Second):
	}
	if len(line) == 0 {
		return wireFail(name, "the router reported delivery but nothing arrived on the socket")
	}
	m, err := wire.Parse(line)
	want := "uds:" + peer(sender)
	if err != nil || m.From != want || m.TagFrom != want || m.FromName != "wire-a" || m.Body != body {
		return wireFail(name, fmt.Sprintf("delivered line has %+v (%v), want from %s from-name wire-a", m, err, want))
	}
	return doctorCheck{Name: name, Level: levelOK, Detail: "the router rewrote from to the sender's peer socket and delivered the body unchanged"}
}
