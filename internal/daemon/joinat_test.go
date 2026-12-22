package daemon

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
)

// A joiner that can only dial beta gets its certificate from alpha, through beta; alpha burns the token.
func TestJoinThroughAMember(t *testing.T) {
	a, b := twoDaemons(t)
	r := a.joinAt(context.Background(), "beta", time.Minute)
	if r.Code != "" || r.Addr != b.Mesh.ListenAddr() {
		t.Fatalf("%+v", r)
	}
	seed, err := JoinAddr(r.Addr)
	if err != nil {
		t.Fatal(err)
	}
	s, err := a.signer.NewToken(time.Minute, 1, []string{r.Addr})
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := pki.ParseToken(s)
	join := func(name string) (*pki.Identity, error) {
		raw, err := net.DialTimeout("tcp", seed, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		_ = raw.SetDeadline(time.Now().Add(20 * time.Second))
		return pki.Join(tok, name, pki.JoinOverConn(tls.Client(raw, pki.JoinClientTLS(tok))))
	}
	id, err := join("gamma")
	if err != nil || id.Machine != "gamma" || id.MeshID != a.Identity.MeshID {
		t.Fatalf("%+v %v", id, err)
	}
	if _, err := join("delta"); err == nil {
		t.Error("the token worked twice")
	}
	until(t, 10*time.Second, "alpha forgets the finished joins", func() bool {
		a.joins.mu.Lock()
		defer a.joins.mu.Unlock()
		return len(a.joins.sessions) == 0
	})
}

func TestJoinRPCLimits(t *testing.T) {
	a, b := twoDaemons(t)
	call := func(d *Daemon, kind string, v any) string {
		body, _ := json.Marshal(v)
		_, err := d.joinRPC(context.Background(), kind, body)
		if err == nil {
			return ""
		}
		return err.(joinErr).code
	}
	id := func(i int) string { return strings.Repeat(string(rune('a'+i)), 32) }
	if c := call(b, meshproto.KindJoinUp, meshproto.JoinData{ID: id(0)}); c != "not_signer" {
		t.Errorf("join_up on a machine without the CA: %q", c)
	}
	if c := call(a, meshproto.KindJoinDown, meshproto.JoinData{ID: id(0)}); c != "not_found" {
		t.Errorf("join_down of no join: %q", c)
	}
	if c := call(a, meshproto.KindJoinOpen, meshproto.JoinOpen{Signer: "beta", TTL: 60}); c != "refused" {
		t.Errorf("the founder takes joins for another: %q", c)
	}
	if c := call(b, meshproto.KindJoinOpen, meshproto.JoinOpen{Signer: "../x", TTL: 60}); c != "bad_request" {
		t.Errorf("bad signer: %q", c)
	}
	for i := 0; i < joinConcurrency; i++ {
		if c := call(a, meshproto.KindJoinUp, meshproto.JoinData{ID: id(i)}); c != "" {
			t.Fatalf("join %d: %q", i, c)
		}
	}
	if c := call(a, meshproto.KindJoinUp, meshproto.JoinData{ID: id(joinConcurrency)}); c != "busy" {
		t.Errorf("one join too many: %q", c)
	}
	if c := call(a, meshproto.KindJoinUp, meshproto.JoinData{ID: id(0), EOF: true}); c != "" {
		t.Errorf("closing: %q", c)
	}
	if c := call(a, meshproto.KindJoinUp, meshproto.JoinData{ID: id(joinConcurrency)}); c != "" {
		t.Errorf("a freed place is not used: %q", c)
	}
}

// The member's join port closes when the time is up.
func TestJoinPortCloses(t *testing.T) {
	a, b := twoDaemons(t)
	r := a.joinAt(context.Background(), "beta", time.Second)
	if r.Code != "" {
		t.Fatalf("%+v", r)
	}
	seed, _ := JoinAddr(b.Mesh.ListenAddr())
	until(t, 5*time.Second, "the port is closed", func() bool {
		c, err := net.DialTimeout("tcp", seed, time.Second)
		if err == nil {
			c.Close()
		}
		return err != nil
	})
}

// A forwarded join that never finishes does not hold up `rsap down`.
func TestUnfinishedJoinDoesNotDelayShutdown(t *testing.T) {
	a, _ := twoDaemons(t)
	body, _ := json.Marshal(meshproto.JoinData{ID: strings.Repeat("a", 32)})
	if _, err := a.joinRPC(context.Background(), meshproto.KindJoinUp, body); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	a.Close()
	if took := time.Since(t0); took > 10*time.Second {
		t.Fatalf("closing took %v", took)
	}
}
