package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/spawn"
	"github.com/jymchng/remote-subagent-plugin/internal/sshconn"
	"github.com/jymchng/remote-subagent-plugin/internal/sshhost"
)

// A guest ends by itself once it has neither a session nor its sponsor, and not before (P35-R19). It opens no TCP port.
func TestGuestEndsWhenNobodyUsesIt(t *testing.T) {
	root, err := osMkdirTemp()
	if err != nil {
		t.Fatal(err)
	}
	m, err := pki.Init(filepath.Join(root, "s"), "alpha", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "g")
	if _, err := pki.NewGuest(home, m.Self.MeshID, "box", m.Self.CACert()); err != nil {
		t.Fatal(err)
	}
	idle := make(chan struct{})
	d, err := New(Config{Machine: "box", Home: home, ClaudeBin: fakeBin, ClaudeHome: filepath.Join(root, "c"), NoDiscover: true,
		SpawnerConfig: func(c *spawn.Config) { c.Guard = func() error { return nil } },
		Guest: &GuestMode{MeshID: m.Self.MeshID, Sponsor: "alpha", Socket: filepath.Join(home, "g.sock"),
			IdleExit: 400 * time.Millisecond, OnIdle: func() { close(idle) }}})
	if err != nil {
		t.Fatal(err)
	}
	d.Registry.Put(entity.Entity{ID: "box/aaaaaaaa", Machine: "box", Role: entity.RoleBG, Status: entity.StatusIdle, UpdatedAt: time.Now().UnixMilli()})
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if u := d.HookURL(); u != "" {
		t.Errorf("a guest serves hooks at %s", u)
	}
	if a := d.JoinListenAddr(); a != "" {
		t.Errorf("a guest admits machines at %s", a)
	}
	select {
	case <-idle:
		t.Fatal("it ended although a session runs")
	case <-time.After(1200 * time.Millisecond):
	}
	d.Registry.Put(entity.Entity{ID: "box/aaaaaaaa", Machine: "box", Role: entity.RoleBG, Status: entity.StatusStopped, UpdatedAt: time.Now().UnixMilli()})
	select {
	case <-idle:
	case <-time.After(10 * time.Second):
		t.Fatal("it did not end")
	}
}

// An Agent call cannot make the daemon connect to a host nobody registered, unless the owner allows that (P35-R3).
func TestAdhocHostNeedsTheSetting(t *testing.T) {
	root, err := osMkdirTemp()
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "h")
	if _, err := pki.Init(home, "alpha", time.Now()); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(root, "ran")
	ssh := filepath.Join(root, "ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\necho x >> "+ran+"\necho 'Permission denied (publickey).' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sshconn.Configure(ssh, time.Second)
	defer sshconn.Configure("ssh", 10*time.Second)
	d, err := New(Config{Machine: "alpha", Home: home, ClaudeBin: fakeBin, ClaudeHome: filepath.Join(root, "c"),
		HookAddr: "127.0.0.1:0", NoDiscover: true, MeshListen: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	try := func(target string, cli bool) string {
		_, _, err := d.sshTarget(context.Background(), target, "", cli)
		if err == nil {
			return ""
		}
		return codeOf(err)
	}
	if c := try("ssh://user@gpu1", false); c != sshhost.CodeAdhoc {
		t.Errorf("off: %q", c)
	}
	if c := try("ssh:gpu1", false); c != sshhost.CodeUnknown {
		t.Errorf("an unregistered name: %q", c)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("ssh ran for a refused call")
	}
	if c := try("ssh://user@gpu1", true); c != sshhost.CodeAuth { // the owner typed it
		t.Errorf("on the command line: %q", c)
	}
	d.cfg.AllowAdhoc = true
	if c := try("ssh://user@gpu1", false); c != sshhost.CodeAuth {
		t.Errorf("allowed: %q", c)
	}
	if n := len(d.guests.table.All()); n != 0 {
		t.Errorf("%d hosts kept that never worked", n)
	}
	for _, bad := range []string{"ssh://-oProxyCommand=x", "ssh://user@gpu1;id", "ssh://"} {
		if c := try(bad, true); c != sshhost.CodeBadRequest {
			t.Errorf("%s: %q", bad, c)
		}
	}

}

// Removing a host and starting its guest exclude each other, and who waited for the removal finds the host gone.
// Otherwise the reconnect loop puts a guest back on a host that is being purged.
func TestNoGuestStartsOnAHostThatIsBeingRemoved(t *testing.T) {
	root, err := osMkdirTemp()
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "h")
	if _, err := pki.Init(home, "alpha", time.Now()); err != nil {
		t.Fatal(err)
	}
	d, err := New(Config{Machine: "alpha", Home: home, ClaudeBin: fakeBin, ClaudeHome: filepath.Join(root, "c"),
		HookAddr: "127.0.0.1:0", NoDiscover: true, MeshListen: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	h := sshhost.Host{Name: "gpu1", Dest: "user@gpu1"}
	if r := d.guests.add(h); r.Code != "" {
		t.Fatal(r.Error)
	}
	st := d.guests.state("gpu1")
	st.start.Lock() // a start is in progress
	removed := make(chan SSHReply, 1)
	go func() { removed <- d.guests.rm(context.Background(), h, "", false) }()
	select {
	case <-removed:
		t.Error("removed while its guest was starting")
	case <-time.After(300 * time.Millisecond):
	}
	st.start.Unlock()
	if r := <-removed; r.Code != "" {
		t.Fatal(r.Error)
	}

	if r := d.guests.add(h); r.Code != "" {
		t.Fatal(r.Error)
	}
	st.start.Lock() // a removal is in progress
	started := make(chan error, 1)
	go func() { _, err := d.guests.ensure(context.Background(), "gpu1", "", false); started <- err }()
	time.Sleep(200 * time.Millisecond)
	if err := d.guests.table.Remove("gpu1"); err != nil {
		t.Fatal(err)
	}
	st.start.Unlock()
	if err := <-started; codeOf(err) != sshhost.CodeUnknown {
		t.Errorf("the start that waited: %v", err)
	}
}
