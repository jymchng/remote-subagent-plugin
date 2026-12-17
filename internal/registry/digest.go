package registry

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"sort"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// Digests (PRD-07 P07-R2). A machine's digest summarises the entities it owns as one hash over
// (ID, UpdatedAt, Status, Alias) of each, in ID order. Two registries that hold the same entities
// of a machine have the same digest, so peers compare one short value per machine instead of
// re-sending the entities, and pull a machine's full set only when its digests differ.
//
// It is a flat hash, not a tree: with at most a few thousand entities per machine and one digest
// per machine, a tree would save no round trip (a difference is repaired with one pull of that
// machine's set either way).

// DigestOf hashes the given entities (all of one machine). Order does not matter.
func DigestOf(ents []entity.Entity) string {
	sorted := make([]entity.Entity, 0, len(ents))
	for _, e := range ents {
		if e.Role == entity.RoleExt {
			continue
		}
		sorted = append(sorted, e)
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	h := sha256.New()
	var num [8]byte
	for _, e := range sorted {
		h.Write([]byte(e.ID))
		h.Write([]byte{0})
		binary.BigEndian.PutUint64(num[:], uint64(e.UpdatedAt))
		h.Write(num[:])
		st := e.Status
		if st == entity.StatusUnreachable {
			st = entity.StatusIdle // a replica's own overlay: an owner never reports itself unreachable
		}
		h.Write([]byte(st))
		h.Write([]byte{0})
		h.Write([]byte(e.Alias))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// Digests returns the digest of every machine this registry holds entities for.
func (r *Registry) Digests() map[string]string {
	by := map[string][]entity.Entity{}
	for _, e := range r.Snapshot().All() {
		by[e.Machine] = append(by[e.Machine], *e)
	}
	out := make(map[string]string, len(by))
	for m, ents := range by {
		out[m] = DigestOf(ents)
	}
	return out
}

// DigestFor is the digest of one machine's entities as held here (the digest of nothing if none).
func (r *Registry) DigestFor(machine string) string {
	var ents []entity.Entity
	for _, e := range r.Snapshot().All() {
		if e.Machine == machine {
			ents = append(ents, *e)
		}
	}
	return DigestOf(ents)
}
