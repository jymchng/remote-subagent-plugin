package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jymchng/remote-subagent-plugin/internal/audit"

	"github.com/jymchng/remote-subagent-plugin/internal/link"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
	"github.com/jymchng/remote-subagent-plugin/internal/rpc"
)

// Relay of spawn, stop and inventory requests through other machines (PRD-06 P06-R11).
//
// With no live link to machine M, the origin wraps the request in a relay_rpc frame and sends it
// to a linked peer P. If P has a direct link to M it forwards the body, byte for byte, and returns
// M's answer (reply or error frame) unchanged. If it has none, it may pass the frame on to ONE
// more machine Q that does (a path origin -> P -> Q -> M), so a request crosses at most
// maxRPCRelays relays. The frame carries its Path (every machine it has been through, origin
// first), so no machine is visited twice and a request is never relayed back to a machine on its
// path. Each relay checks that the path's last entry is the machine the frame arrived from, so a
// member cannot invent an earlier path; and that Hops equals the number of relays already crossed.
//
// Trust (D15): every mesh member is trusted by the mesh CA, so a relay could read or drop the
// request, and M sees the request as coming from the machine it is linked to (the link proves that
// machine, not the origin). That is the same trust the message relay in relay.go gives a relay. What
// a relay cannot do is make M run something the origin did not ask for through the origin's
// authority: M's RPC server grants a mesh member nothing more than a direct link would. The body is
// never edited.
//
// Spawn ambiguity (rpc.NotSent): a relay that has no path says so with relay_unreachable and nothing
// was sent onward, so the origin (or the relay before it) tries the next candidate and, if all
// refuse, reports the request as NOT sent. A relay that sent the request and lost the answer says
// relay_ambiguous; that travels back unchanged and nobody retries it elsewhere, because the session
// may already exist.

// maxRPCRelays is how many machines may sit between the origin and the target of an RPC.
const maxRPCRelays = 2

// relayable are the kinds a relay will forward.
func relayable(kind string) bool {
	switch kind {
	case meshproto.KindSpawn, meshproto.KindStop, meshproto.KindInventory, meshproto.KindResult, meshproto.KindWorkspace,
		meshproto.KindJoinOpen, meshproto.KindJoinUp, meshproto.KindJoinDown:
		return true
	}
	return false
}

// handleRelayRPC runs on the relay P: it forwards one request to its direct peer.
func (m *Mesh) handleRelayRPC(peer string) link.Handler {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var r meshproto.RelayRPC
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, coded("bad_request", "relay_rpc: "+err.Error())
		}
		if !relayable(r.Kind) {
			return nil, coded("bad_request", "relay_rpc: cannot relay kind "+r.Kind)
		}
		// The path says where the frame has been. Its first entry is the origin and its last the
		// machine the frame arrived from (the link proves that one).
		if len(r.Path) == 0 {
			r.Path = []string{r.Origin}
		}
		if r.Path[0] != r.Origin || r.Path[len(r.Path)-1] != peer {
			return nil, coded("forbidden", "relay_rpc: path "+fmt.Sprint(r.Path)+" does not match origin "+r.Origin+" on a link from "+peer)
		}
		if r.Hops != len(r.Path)-1 || r.Hops >= maxRPCRelays { // this machine would be relay number Hops+1
			return nil, coded("forbidden", "relay_rpc: too many relays")
		}
		seen := map[string]bool{m.cfg.Machine: true}
		for _, p := range r.Path {
			if seen[p] {
				return nil, coded("forbidden", "relay_rpc: loop in path "+fmt.Sprint(r.Path))
			}
			seen[p] = true
		}
		if r.Target == "" || seen[r.Target] && r.Target != m.cfg.Machine { // never back to a machine on the path
			return nil, coded(meshproto.CodeRelayUnreachable, "relay_rpc: bad target")
		}
		if r.Target == m.cfg.Machine { // we are the target after all: serve it
			return m.serveRPC(ctx, peer, r.Kind, r.Body) // the actor is the relay (S-8)
		}
		if c := m.connTo(r.Target); c != nil {
			return m.forwardRPC(ctx, c, r.Target, r.Kind, r.Body)
		}
		if m.ownHost(r.Target) { // P35-R2: any member may use a host registered here; its guest starts on demand
			if err := m.cfg.EnsureGuest(ctx, r.Target); err != nil {
				var ce interface{ ErrorCode() string }
				if errors.As(err, &ce) {
					return nil, coded(ce.ErrorCode(), err.Error())
				}
				return nil, coded("guest_bootstrap_failed", err.Error())
			}
			if c := m.connTo(r.Target); c != nil {
				return m.forwardRPC(ctx, c, r.Target, r.Kind, r.Body)
			}
		}
		// no direct link to the target: one more relay, if the budget allows
		if r.Hops+1 >= maxRPCRelays {
			return nil, coded(meshproto.CodeRelayUnreachable, "no link from "+m.cfg.Machine+" to "+r.Target)
		}
		next := r
		next.Hops++
		next.Path = append(append([]string(nil), r.Path...), m.cfg.Machine)
		wrapped, err := json.Marshal(next)
		if err != nil {
			return nil, coded(meshproto.CodeRelayUnreachable, err.Error())
		}
		for _, c := range m.relayCandidates("") {
			if seen[c.Peer().Machine] {
				continue
			}
			rk, rep, err := c.Call(ctx, meshproto.ClassOf(r.Kind), meshproto.KindRelayRPC, wrapped)
			var re *link.RemoteError
			switch {
			case err == nil:
				_ = rk
				return rep, nil
			case errors.As(err, &re):
				if re.Code == meshproto.CodeRelayUnreachable {
					continue // that machine has no path either; nothing was sent onward
				}
				return nil, coded(re.Code, re.Message) // refusal or ambiguity: pass it back unchanged
			default:
				return nil, coded(meshproto.CodeRelayAmbiguous, fmt.Sprintf("relay to %s: %v", c.Peer().Machine, err))
			}
		}
		return nil, coded(meshproto.CodeRelayUnreachable, "no path from "+m.cfg.Machine+" to "+r.Target)
	}
}

// forwardRPC sends the request over a direct link and returns the target's answer unchanged.
func (m *Mesh) forwardRPC(ctx context.Context, c *link.Conn, target, kind string, body []byte) ([]byte, error) {
	_, rep, err := c.Call(ctx, meshproto.ClassOf(kind), kind, body)
	var re *link.RemoteError
	switch {
	case err == nil:
		return rep, nil
	case errors.As(err, &re): // the target answered: pass its refusal through unchanged
		return nil, coded(re.Code, re.Message)
	default:
		return nil, coded(meshproto.CodeRelayAmbiguous, fmt.Sprintf("relay to %s: %v", target, err))
	}
}

// serveRPC runs a request from peer on this machine's RPC server.
func (m *Mesh) serveRPC(ctx context.Context, peer, kind string, body []byte) ([]byte, error) {
	ctx = audit.WithActor(ctx, audit.Actor{Machine: peer})
	switch kind {
	case meshproto.KindJoinOpen, meshproto.KindJoinUp, meshproto.KindJoinDown:
		if m.cfg.JoinRPC == nil {
			return nil, coded("unsupported", "this machine does not serve "+kind)
		}
		return m.cfg.JoinRPC(ctx, kind, body)
	}
	srv := m.cfg.Local.Server
	if srv == nil {
		return nil, coded("unsupported", "this machine does not serve "+kind)
	}
	switch kind {
	case meshproto.KindSpawn:
		return srv.HandleSpawn(ctx, body)
	case meshproto.KindStop:
		return srv.HandleStop(ctx, body)
	case meshproto.KindResult:
		return srv.HandleResult(ctx, body)
	case meshproto.KindWorkspace:
		return srv.HandleWorkspace(ctx, body)
	default:
		return srv.HandleInventory(ctx, body)
	}
}

// callViaRelay is Call's fallback when there is no direct link to machine.
func (m *Mesh) callViaRelay(ctx context.Context, machine, kind string, body []byte) (string, []byte, error) {
	if !relayable(kind) {
		return "", nil, rpc.NotSent(fmt.Errorf("no live link to %q", machine))
	}
	cands := m.relayCandidates(machine)
	if len(cands) == 0 {
		return "", nil, rpc.NotSent(fmt.Errorf("no live link to %q", machine))
	}
	wrapped, err := json.Marshal(meshproto.RelayRPC{Origin: m.cfg.Machine, Target: machine, Kind: kind, Body: body, Path: []string{m.cfg.Machine}})
	if err != nil {
		return "", nil, rpc.NotSent(err)
	}
	for _, c := range cands {
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		rk, reply, err := c.Call(ctx, meshproto.ClassOf(kind), meshproto.KindRelayRPC, wrapped)
		var re *link.RemoteError
		switch {
		case err == nil:
			return rk, reply, nil
		case errors.As(err, &re):
			if re.Code == meshproto.CodeRelayUnreachable {
				continue // this relay has no path; nothing was sent onward, try the next
			}
			if re.Code == meshproto.CodeRelayAmbiguous {
				return "", nil, fmt.Errorf("relay via %s: %s", c.Peer().Machine, re.Message) // may have run: no retry elsewhere
			}
			// the target (or the relay) answered with a refusal: that is a reply, as for a direct call
			if len(reply) == 0 {
				reply, _ = json.Marshal(meshproto.ErrorBody{Code: re.Code, Message: re.Message})
			}
			return meshproto.KindError, reply, nil
		default:
			return "", nil, err // the request may have left: ambiguous, like a direct call
		}
	}
	return "", nil, rpc.NotSent(fmt.Errorf("no live path to %q (tried %d relay(s))", machine, len(cands)))
}
