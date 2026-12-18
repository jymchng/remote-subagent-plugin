package hook

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/peers"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// rawHTTP writes req to the hook port as raw bytes and returns the status code, so the test controls
// the request line and headers exactly (absolute-form URIs, missing Host, duplicate headers).
func rawHTTP(t *testing.T, port int, req string) int {
	t.Helper()
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("no response to %q: %v", req, err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// P22 acceptance: a foreign Host header or a missing bearer token yields 421 or 401 on the hook
// port, and a matching Agent call that fails either check never reaches the spawner.
func TestSecurityHookPortRefusesForeignHostAndMissingToken(t *testing.T) {
	sp := &fakeSpawner{res: goodResult}
	ts := startServer(t, newHandler(sp), nil)
	body := string(rawPayload("Agent", "LocalClaudeSession", "--name x\ndo it"))
	hostOK := fmt.Sprintf("127.0.0.1:%d", ts.port)
	post := func(lines ...string) string {
		return "POST " + PathPreToolUse + " HTTP/1.1\r\n" + strings.Join(lines, "\r\n") +
			fmt.Sprintf("\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(body)) + body
	}
	cases := []struct {
		name string
		req  string
		want int
	}{
		{"no token", post("Host: " + hostOK), 401},
		{"empty bearer", post("Host: "+hostOK, "Authorization: Bearer "), 401},
		{"basic scheme", post("Host: "+hostOK, "Authorization: Basic "+testToken), 401},
		{"token without scheme", post("Host: "+hostOK, "Authorization: "+testToken), 401},
		{"token in query only", strings.Replace(post("Host: "+hostOK), PathPreToolUse, PathPreToolUse+"?token="+testToken, 1), 401},
		{"token in another header", post("Host: "+hostOK, "X-Rsap-Token: "+testToken), 401},
		{"dns rebinding host", post("Host: attacker.example:"+fmt.Sprint(ts.port), "Authorization: Bearer "+testToken), 421},
		{"foreign host, no token", post("Host: attacker.example"), 421},
		{"loopback ip, wrong port", post("Host: 127.0.0.1:1", "Authorization: Bearer "+testToken), 421},
		{"absolute-form URI to a foreign host", strings.Replace(post("Host: "+hostOK, "Authorization: Bearer "+testToken),
			"POST "+PathPreToolUse, "POST http://attacker.example"+PathPreToolUse, 1), 421},
		{"HTTP/1.0 without Host", "POST " + PathPreToolUse + " HTTP/1.0\r\nAuthorization: Bearer " + testToken +
			fmt.Sprintf("\r\nContent-Length: %d\r\n\r\n", len(body)) + body, 421},
	}
	for _, c := range cases {
		if got := rawHTTP(t, ts.port, c.req); got != c.want {
			t.Errorf("%s: status %d, want %d", c.name, got, c.want)
		}
	}
	if n := sp.n(); n != 0 {
		t.Fatalf("%d refused requests reached the spawner", n)
	}
	// the same request with the right Host and token is served (the cases above were refused for
	// the reason they name, not because the request was broken)
	if got := rawHTTP(t, ts.port, post("Host: "+hostOK, "Authorization: Bearer "+testToken)); got != 200 {
		t.Fatalf("good request: %d", got)
	}
	if sp.n() != 1 {
		t.Fatal("the good request did not reach the spawner")
	}
}

// P22 acceptance (alias and flag grammar): whatever a model writes in an Agent call, the alias and
// machine the parser accepts can only name a socket directly inside the peers directory.
func FuzzSecurityGrammarNeverYieldsAPathOutsidePeers(f *testing.F) {
	for _, s := range []string{
		"--name ../../etc/passwd\nx", "--name a/b\nx", "--name ..\nx", "--name '@all'\nx", "--name \"x\x00y\"\nx",
		"--machine ../x --name y\nz", "--machine a/b\nx", "--name machine:evil\nx", "--name=.tmp-1\nx",
		"--name [REMOTE] [LOCAL] ok\nx", "--name " + strings.Repeat("a", 300) + "\nx", "--cwd /etc --name ok\nx",
	} {
		f.Add(s, "d", "")
	}
	root := f.TempDir()
	dir := filepath.Join(root, "peers")
	p := peers.New(peers.Config{Dir: dir, Machine: "box"}, registry.New("box"), nopHandler{})
	inside := func(t *testing.T, what, path string) {
		if path == "" {
			return
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || rel != filepath.Base(path) || strings.HasPrefix(rel, ".") || strings.ContainsAny(rel, "/\\\x00") {
			t.Fatalf("%s socket %q is not directly inside %s", what, path, dir)
		}
	}
	f.Fuzz(func(t *testing.T, prompt, desc, name string) {
		for _, kind := range []Kind{KindLocal, KindRemote} {
			c, err := ParseCall(kind, ToolInput{Prompt: prompt, Description: desc, Name: name}, fixedOpts())
			if err != nil {
				continue
			}
			machine := "box"
			if c.Machine != "" && c.Machine != "auto" {
				if !entity.ValidMachine(c.Machine) {
					t.Fatalf("machine %q accepted", c.Machine)
				}
				machine = c.Machine
			}
			id, err := entity.MakeID(machine, "0123abcd")
			if err != nil {
				t.Fatalf("MakeID(%q): %v", machine, err)
			}
			e := entity.Entity{ID: id, Machine: machine, Alias: c.Alias}
			inside(t, "entity", p.SocketFor(e))
			if c.Alias == "" || entity.ValidAlias(c.Alias) != nil {
				t.Fatalf("alias %q accepted", c.Alias)
			}
			// the alias socket name peers builds is "@" + alias + ".sock"
			inside(t, "alias", filepath.Join(dir, "@"+c.Alias+".sock"))
		}
	})
}

type nopHandler struct{}

func (nopHandler) Handle(context.Context, string, []byte) []byte { return nil }
