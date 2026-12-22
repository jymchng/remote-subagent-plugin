package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/audit"
	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// Alias reservation round (PRD-07 P07-R4, D18). In normal operation a spawner reserves an alias
// with a majority of the alive members BEFORE it starts the session, so a collision is refused
// with alias_taken instead of being settled afterwards by renaming one session. The deterministic
// rule (lowest claim stamp, then machine) still decides races after a partition.
//
// A member grants a claim unless
//   - its registry holds the alias for another entity (a live session or a local reservation), or
//   - it has granted the alias to another claimant whose grant has not expired or been cancelled
//     and whose claim (stamp, machine) is earlier than this one.
//
// Grants are kept in GrantsFile, written before the reply is sent: a member that restarts in the
// middle of somebody's spawn must not hand the alias to a second claimant.
//
// Grants expire after GrantTTL if the claimant never confirms: a spawner that dies mid-round must
// not hold an alias forever. The claimant confirms simply by registering the session (the alias is
// then held by the registry), so no separate confirm frame is needed.

// ErrAliasRefused is returned by ReserveAliasQuorum when a majority did not grant the alias.
var ErrAliasRefused = errors.New("mesh: alias refused by a majority of members")

// GrantTTL is how long a member keeps a grant nobody confirmed.
const GrantTTL = 2 * time.Minute

type grant struct {
	id      entity.ID
	stamp   int64
	machine string
	until   time.Time
}

type aliasBook struct {
	mu     sync.Mutex
	grants map[string]grant // by alias
}

func claimEarlier(aStamp int64, aMachine string, bStamp int64, bMachine string) bool {
	if aStamp != bStamp {
		return aStamp < bStamp
	}
	return aMachine < bMachine
}

// grantAlias decides one claim from `machine` and records the decision in the audit trail.
func (m *Mesh) grantAlias(machine string, q meshproto.AliasReserve) meshproto.AliasReserveReply {
	r := m.decideAlias(machine, q)
	ev := audit.Event{Op: audit.OpAliasGrant, Machine: m.cfg.Machine, ActorMachine: machine, ActorEntity: string(q.ID),
		Target: string(q.ID), Alias: q.Alias}
	if !r.Granted {
		ev.Result, ev.Detail = audit.ResultRefused, "held by "+string(r.Holder)
	}
	_ = m.auditLog().Record(ev)
	return r
}

// auditLog is the audit trail beside the grants file (both live in RSAP_HOME); a mesh without a
// grants file (tests) records nothing.
func (m *Mesh) auditLog() *audit.Log {
	if m.cfg.GrantsFile == "" {
		return nil
	}
	return audit.For(filepath.Dir(m.cfg.GrantsFile))
}

func (m *Mesh) decideAlias(machine string, q meshproto.AliasReserve) meshproto.AliasReserveReply {
	if holder, ok := m.cfg.Registry.AliasHeld(q.Alias); ok && holder != q.ID {
		return meshproto.AliasReserveReply{Holder: holder}
	}
	now := m.cfg.Now()
	m.alias.mu.Lock()
	defer m.alias.mu.Unlock()
	if m.alias.grants == nil {
		m.alias.grants = map[string]grant{}
	}
	for a, g := range m.alias.grants {
		if !now.Before(g.until) {
			delete(m.alias.grants, a)
		}
	}
	if g, ok := m.alias.grants[q.Alias]; ok && now.Before(g.until) && g.id != q.ID {
		if !claimEarlier(q.Stamp, machine, g.stamp, g.machine) {
			return meshproto.AliasReserveReply{Holder: g.id}
		}
	}
	m.alias.grants[q.Alias] = grant{id: q.ID, stamp: q.Stamp, machine: machine, until: now.Add(GrantTTL)}
	m.saveGrants()
	return meshproto.AliasReserveReply{Granted: true}
}

func (m *Mesh) cancelAlias(q meshproto.AliasReserve) { m.cancelAliasBy("", q) }

// cancelAliasBy drops the grant for (alias, id) that `machine` asked to cancel.
func (m *Mesh) cancelAliasBy(machine string, q meshproto.AliasReserve) {
	m.alias.mu.Lock()
	defer m.alias.mu.Unlock()
	if g, ok := m.alias.grants[q.Alias]; ok && g.id == q.ID {
		delete(m.alias.grants, q.Alias)
		m.saveGrants()
		_ = m.auditLog().Record(audit.Event{Op: audit.OpAliasCancel, Machine: m.cfg.Machine, ActorMachine: machine,
			ActorEntity: string(q.ID), Target: string(q.ID), Alias: q.Alias})
	}
}

// savedGrant is a grant as stored in GrantsFile.
type savedGrant struct {
	Alias   string    `json:"alias"`
	ID      entity.ID `json:"id"`
	Stamp   int64     `json:"stamp"`
	Machine string    `json:"machine"`
	Until   time.Time `json:"until"`
}

// saveGrants writes the grants atomically. Called with m.alias.mu held. A failure is logged and the
// grant stands in memory: refusing every spawn because a disk is full would be worse.
func (m *Mesh) saveGrants() {
	if m.cfg.GrantsFile == "" {
		return
	}
	out := make([]savedGrant, 0, len(m.alias.grants))
	for a, g := range m.alias.grants {
		out = append(out, savedGrant{a, g.id, g.stamp, g.machine, g.until})
	}
	b, _ := json.Marshal(out)
	tmp := m.cfg.GrantsFile + ".tmp"
	err := os.WriteFile(tmp, b, 0o600)
	if err == nil {
		err = os.Rename(tmp, m.cfg.GrantsFile)
	}
	if err != nil {
		m.log.Warn("alias grants not saved", "err", err)
	}
}

// loadGrants restores the unexpired grants. An unreadable file is ignored: grants last two minutes.
func (m *Mesh) loadGrants() {
	if m.cfg.GrantsFile == "" {
		return
	}
	b, err := os.ReadFile(m.cfg.GrantsFile)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var in []savedGrant
	if err == nil {
		err = json.Unmarshal(b, &in)
	}
	if err != nil {
		m.log.Warn("alias grants not restored", "err", err)
		return
	}
	m.alias.grants = map[string]grant{}
	for _, g := range in {
		if m.cfg.Now().Before(g.Until) {
			m.alias.grants[g.Alias] = grant{id: g.ID, stamp: g.Stamp, machine: g.Machine, until: g.Until}
		}
	}
}

func (m *Mesh) handleAliasReserve(peer string) func(ctx context.Context, body []byte) ([]byte, error) {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var q meshproto.AliasReserve
		if err := json.Unmarshal(body, &q); err != nil {
			return nil, coded("bad_request", "alias_reserve: "+err.Error())
		}
		if entity.ValidAlias(q.Alias) != nil || q.ID == "" {
			return nil, coded("bad_request", "alias_reserve: bad alias or id")
		}
		m.cfg.Registry.Observe(q.Stamp)
		if q.Cancel {
			m.cancelAliasBy(peer, q)
			return nil, nil
		}
		return reply(m.grantAlias(peer, q))
	}
}

// ReserveAliasQuorum asks the alive members for `alias` on behalf of entity id. The claimant counts
// as one grant (the caller has already checked its own registry). It returns nil when a majority of
// (alive members + self) granted, ErrAliasRefused when a majority could not be reached because
// members REFUSED, and nil too when fewer than a majority are reachable at all (partition: the spawn
// proceeds on the local reservation and the deterministic rule settles any clash later, P07-R4).
// A second return value reports the members asked and the grants given, for logs.
func (m *Mesh) ReserveAliasQuorum(ctx context.Context, alias string, id entity.ID) (asked, granted int, err error) {
	peers := slices.DeleteFunc(m.Peers(), m.isGuest) // a guest has no vote; its sessions are in our registry
	if len(peers) == 0 {
		return 0, 0, nil
	}
	q := meshproto.AliasReserve{Alias: alias, ID: id, Stamp: m.cfg.Registry.Stamp()}
	body, _ := json.Marshal(q)
	type ans struct {
		ok      bool
		refused bool
	}
	out := make(chan ans, len(peers))
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, p := range peers {
		p := p
		go func() {
			c := m.connTo(p)
			if c == nil {
				out <- ans{}
				return
			}
			kind, rep, cerr := c.Call(cctx, meshproto.ClassReg, meshproto.KindAliasReserve, body)
			if cerr != nil || kind == meshproto.KindError {
				out <- ans{} // unreachable or an older build: not a refusal
				return
			}
			var r meshproto.AliasReserveReply
			if json.Unmarshal(rep, &r) != nil {
				out <- ans{}
				return
			}
			out <- ans{ok: r.Granted, refused: !r.Granted}
		}()
	}
	refused := 0
	for range peers {
		a := <-out
		asked++
		if a.ok {
			granted++
		}
		if a.refused {
			refused++
		}
	}
	members := len(peers) + 1 // alive members and ourselves
	need := members/2 + 1
	if granted+1 >= need {
		return asked, granted, nil
	}
	if refused > 0 && refused >= members-need+1 {
		m.ReleaseAliasGrants(alias, id)
		return asked, granted, ErrAliasRefused
	}
	// not enough answers either way (members away, a partition): fall back to the local reservation
	return asked, granted, nil
}

// ReleaseAliasGrants tells every member to forget the grant for (alias, id): the spawn failed.
func (m *Mesh) ReleaseAliasGrants(alias string, id entity.ID) {
	body, _ := json.Marshal(meshproto.AliasReserve{Alias: alias, ID: id, Cancel: true})
	for _, p := range m.Peers() {
		if c := m.connTo(p); c != nil {
			_ = c.Send(meshproto.ClassReg, meshproto.KindAliasReserve, body)
		}
	}
}

// DropRegistryFramesForTest makes this mesh lose every direct registry frame it receives, as a flaky
// link would, so a test can have a member that does not yet know a session another member holds.
func (m *Mesh) DropRegistryFramesForTest(on bool) { m.regsync.drop.Store(on) }
