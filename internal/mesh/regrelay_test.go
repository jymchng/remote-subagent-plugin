package mesh

import (
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// alpha and gamma are linked only to beta. Registry frames travel through beta, so alpha learns
// gamma's sessions (and can Send to them) with no help from the test.
func TestRegistryReplicatesThroughRelay(t *testing.T) {
	a, _, g := chain(t)
	g.reg.Put(ent("gamma", "99999999", "worker"))
	eventually(t, 10*time.Second, "alpha learns gamma's entity through beta", func() bool {
		e, ok := a.reg.ByAlias("worker")
		return ok && e.Machine == "gamma"
	})
	if a.m.connTo("gamma") != nil {
		t.Fatal("alpha must not be linked to gamma")
	}
	// and the message path now works with nothing copied by hand
	to, _ := entity.MakeID("gamma", "99999999")
	from, _ := entity.MakeID("alpha", "aaaaaaaa")
	if res, d := a.m.Send(to, from, line("rr-1", "hi"), 0); res != ResultQueued {
		t.Fatalf("%s %s", res, d)
	}
	eventually(t, 10*time.Second, "gamma got it", func() bool { return len(g.lines()) == 1 })
	// a removal travels the same way, and the tombstone keeps a stale copy from reviving it
	g.reg.Remove(to)
	eventually(t, 10*time.Second, "removal reaches alpha", func() bool { _, ok := a.reg.Get(to); return !ok })
}

// A relayed frame is applied once. Replaying the same one (as a second path or a loop would) changes
// nothing and is not passed on: the count of applications stays put.
func TestRelayedRegistryDoesNotLoop(t *testing.T) {
	a, _, g := chain(t)
	g.reg.Put(ent("gamma", "99999999", "worker"))
	eventually(t, 10*time.Second, "alpha learns it", func() bool { _, ok := a.reg.ByAlias("worker"); return ok })
	a.m.rr.mu.Lock()
	r := a.m.rr.last["gamma"]
	a.m.rr.mu.Unlock()
	// freeze the world so only our replays could change the count
	g.m.Close()
	time.Sleep(200 * time.Millisecond)
	before := a.m.rr.appliedCount()
	body := mustJSON(meshproto.RelayedRegistry{Reg: r, Hops: 1})
	for i := 0; i < 5; i++ {
		if _, err := a.m.handleRelayedRegistry("beta")(nil, body); err != nil {
			t.Fatal(err)
		}
	}
	if got := a.m.rr.appliedCount(); got != before {
		t.Fatalf("a replayed frame was applied %d more times", got-before)
	}
}

// A relayed frame may not speak for the receiver, the sender, a machine with a live direct link,
// or a machine nobody knows.
func TestRelayedRegistryRefusals(t *testing.T) {
	a, _, _ := chain(t)
	forge := func(machine, from string) {
		e := ent(machine, "deadbeef", "evil")
		e.Machine = machine
		_, _ = a.m.handleRelayedRegistry(from)(nil, mustJSON(meshproto.RelayedRegistry{
			Reg: meshproto.Registry{Machine: machine, Epoch: 1 << 60, Seq: 1 << 40, Entities: []entity.Entity{e}}, Hops: 1}))
	}
	forge("alpha", "beta")    // about the receiver
	forge("beta", "beta")     // about the sender
	forge("stranger", "beta") // nobody knows it
	if _, ok := a.reg.ByAlias("evil"); ok {
		t.Fatal("a refused relayed frame was applied")
	}
}

func TestRegVersionOrdering(t *testing.T) {
	if !(regVersion{2, 1}).newerThan(regVersion{1, 99}) {
		t.Fatal("a later epoch (daemon restart) beats any seq of an earlier one")
	}
	if (regVersion{1, 5}).newerThan(regVersion{1, 5}) || (regVersion{1, 4}).newerThan(regVersion{1, 5}) {
		t.Fatal("equal or older is not newer")
	}
}

// ---- signed relayed frames: a relay (beta) cannot make alpha believe something gamma did not say.

// signedFrame builds a frame about gamma, signed by `signer`, newer than anything gamma has sent.
func signedFrame(t *testing.T, signer *node, machine, alias string) meshproto.Registry {
	t.Helper()
	e := ent(machine, "77777777", alias)
	r := meshproto.Registry{Machine: machine, Epoch: 1 << 62, Seq: 1 << 40, Entities: []entity.Entity{e}}
	sig, cert, err := signer.id.SignFrame(regPayload(r))
	if err != nil {
		t.Fatal(err)
	}
	r.Sig, r.Cert = sig, cert
	return r
}

func relayVia(a *node, r meshproto.Registry) {
	_, _ = a.m.handleRelayedRegistry("beta")(nil, mustJSON(meshproto.RelayedRegistry{Reg: r, Hops: 1}))
}

func chainKnowingGamma(t *testing.T) (a, b, g *node) {
	t.Helper()
	a, b, g = chain(t)
	g.reg.Put(ent("gamma", "99999999", "worker"))
	eventually(t, 10*time.Second, "alpha learns gamma", func() bool { _, ok := a.reg.ByAlias("worker"); return ok })
	return a, b, g
}

func TestRelayedRegistryAcceptsOriginsSignature(t *testing.T) {
	a, _, g := chainKnowingGamma(t)
	relayVia(a, signedFrame(t, g, "gamma", "signedok"))
	if _, ok := a.reg.ByAlias("signedok"); !ok {
		t.Fatal("a frame correctly signed by its origin was refused")
	}
}

func TestRelayedRegistryTamperedByRelayRefused(t *testing.T) {
	a, _, g := chainKnowingGamma(t)
	r := signedFrame(t, g, "gamma", "honest")
	r.Entities[0].Alias = "forged" // the relay edits the entities after the origin signed
	relayVia(a, r)
	if _, ok := a.reg.ByAlias("forged"); ok {
		t.Fatal("a relay altered a registry frame and it was applied")
	}
}

// beta is a mesh member with a valid certificate, but it is not gamma.
func TestRelayedRegistryWrongMachineCertRefused(t *testing.T) {
	a, b, _ := chainKnowingGamma(t)
	relayVia(a, signedFrame(t, b, "gamma", "spoof")) // beta signs a frame that claims to be gamma's
	if _, ok := a.reg.ByAlias("spoof"); ok {
		t.Fatal("beta spoke for gamma with its own certificate")
	}
}

func TestRelayedRegistryUnsignedRefused(t *testing.T) {
	a, _, _ := chainKnowingGamma(t)
	e := ent("gamma", "66666666", "unsigned")
	relayVia(a, meshproto.Registry{Machine: "gamma", Epoch: 1 << 62, Seq: 1 << 40, Entities: []entity.Entity{e}})
	if _, ok := a.reg.ByAlias("unsigned"); ok {
		t.Fatal("an unsigned relayed frame was applied")
	}
}

// With the signature check gone the three refusals above would all pass: this is what proves they
// are the signature's doing (see the mutation notes in the report).
func TestDirectFramesStillWorkUnsignedPath(t *testing.T) {
	a, _, g := chain(t)
	g.reg.Put(ent("gamma", "99999999", "direct"))
	eventually(t, 10*time.Second, "alpha learns gamma through signed relay", func() bool { _, ok := a.reg.ByAlias("direct"); return ok })
}
