package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/mesh"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
)

// Two daemons whose certificates are 61 days old. While the founder is away beta must say why it
// cannot renew; once the founder is up both get a new certificate, on disk too, with no restart.
func TestDaemonsRenewTheirCertificates(t *testing.T) {
	root, err := osMkdirTemp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeAll(root) })
	past := time.Now().Add(-61 * 24 * time.Hour)
	ah, bh := filepath.Join(root, "a"), filepath.Join(root, "b")
	m, err := pki.Init(ah, "alpha", past)
	if err != nil {
		t.Fatal(err)
	}
	m.Now = func() time.Time { return past }
	ts, err := m.NewToken(time.Hour, 1, []string{"127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := pki.ParseToken(ts)
	beta, err := pki.Join(tok, "beta", m.HandleJoin)
	if err != nil {
		t.Fatal(err)
	}
	if err := beta.Save(bh); err != nil {
		t.Fatal(err)
	}
	ma := freeAddr(t)
	mk := func(name, home, listen string, peers []mesh.Peer) *Daemon {
		d, err := New(Config{Machine: name, Home: home, ClaudeBin: fakeBin, ClaudeHome: filepath.Join(root, "c"),
			HookAddr: "127.0.0.1:0", NoDiscover: true, MeshListen: listen, MeshPeers: peers, RenewEvery: 50 * time.Millisecond,
			SpawnerConfig: func(c *spawn.Config) { c.Guard = func() error { return nil } }})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.Close)
		return d
	}
	b := mk("beta", bh, "127.0.0.1:0", []mesh.Peer{{Machine: "alpha", Addr: ma}})
	waitFor(t, 5*time.Second, "beta reports that it cannot renew", func() bool { return b.status().CertError != "" })

	a := mk("alpha", ah, ma, nil)
	if a.Identity.RenewalDue() {
		t.Fatal("the founder did not renew itself at start")
	}
	waitFor(t, 20*time.Second, "beta renewed", func() bool { return !b.Identity.RenewalDue() && b.status().CertError == "" })
	for home, d := range map[string]*Daemon{ah: a, bh: b} {
		id, err := pki.Load(home)
		if err != nil {
			t.Fatal(err)
		}
		if id.Serial().Cmp(d.Identity.Serial()) != 0 {
			t.Fatalf("%s: the stored certificate is not the one in use", d.cfg.Machine)
		}
	}
	if len(b.Mesh.Peers()) != 1 {
		t.Fatal("the link did not survive the renewal")
	}
}
