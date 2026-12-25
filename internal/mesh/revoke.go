package mesh

import (
	"encoding/json"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/wheel"
)

// Revocation (PRD-04 P04-R7). The CA-signed list lives in pki; the mesh only carries it. Every
// gossip frame includes the sender's list, the receiver stores it when it verifies and is newer
// (Config.StoreRevocations does the signature check), then closes links to revoked machines and
// refuses new ones. A founder's `rsap mesh revoke` writes the file; revokeWatch notices it.

type revokedSet struct {
	Version  int64    `json:"version"`
	Machines []string `json:"machines"`
}

// loadRevoked refreshes the cached set from Config.Revocations. It reports whether it changed.
func (m *Mesh) loadRevoked() bool {
	if m.cfg.Revocations == nil {
		return false
	}
	raw := m.cfg.Revocations()
	var rs revokedSet
	if len(raw) > 0 {
		if json.Unmarshal(raw, &rs) != nil {
			return false
		}
	}
	m.rmu.Lock()
	defer m.rmu.Unlock()
	if rs.Version == m.revVersion && m.revSet != nil {
		return false
	}
	m.revVersion = rs.Version
	m.revSet = map[string]bool{}
	for _, n := range rs.Machines {
		m.revSet[n] = true
	}
	return true
}

// IsRevoked reports whether the machine is on the current list.
func (m *Mesh) IsRevoked(machine string) bool {
	m.rmu.Lock()
	defer m.rmu.Unlock()
	return m.revSet[machine]
}

// orphanRevoked marks the sessions of every revoked machine `orphaned` (P04-R8): their owner can no
// longer be reached or trusted, which is different from a machine that is merely away. They stay in
// the registry until the machine's NEW incarnation announces its own entities (ReplaceMachine).
func (m *Mesh) orphanRevoked() {
	m.rmu.Lock()
	var names []string
	for n := range m.revSet {
		names = append(names, n)
	}
	m.rmu.Unlock()
	for _, n := range names {
		if n != m.cfg.Machine {
			m.cfg.Registry.MarkMachine(n, entity.StatusOrphaned)
		}
	}
}

// applyRevoked closes every live link to a revoked machine.
func (m *Mesh) applyRevoked() {
	defer m.orphanRevoked()
	m.mu.RLock()
	var drop []string
	for n, p := range m.peers {
		if p.conn != nil && m.IsRevoked(n) {
			drop = append(drop, n)
		}
	}
	conns := make([]interface{ Close() error }, 0, len(drop))
	for _, n := range drop {
		conns = append(conns, m.peers[n].conn)
	}
	m.mu.RUnlock()
	for i, c := range conns {
		m.log.Warn("closing link to revoked machine", "peer", drop[i])
		_ = c.Close()
	}
}

// acceptRevoked handles a list received by gossip. It reports whether our list changed.
func (m *Mesh) acceptRevoked(raw []byte) bool {
	if m.cfg.StoreRevocations == nil || len(raw) == 0 {
		return false
	}
	changed, err := m.cfg.StoreRevocations(raw)
	if err != nil {
		m.log.Warn("revocation list from peer refused", "err", err)
		return false
	}
	if changed && m.loadRevoked() {
		m.applyRevoked()
		return true
	}
	return false
}

// revokeWatch picks up a list written locally (the founder ran `rsap mesh revoke`).
func (m *Mesh) revokeWatch(done <-chan struct{}) {
	m.loadRevoked()
	t := wheel.NewTicker(m.cfg.RevokePoll)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			if m.loadRevoked() {
				m.applyRevoked()
				m.broadcastGossip()
			}
		}
	}
}
