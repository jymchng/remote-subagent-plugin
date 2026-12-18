package registry

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	hashpkg "hash"
	"sort"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// Digests (PRD-07 P07-R2) are a two-level Merkle tree per machine. A machine's entities fall into
// DigestBuckets buckets by ID; each bucket has a hash, and the root is the hash of the bucket hashes.
//
// Peers compare one root per machine on every heartbeat. Only for a machine whose roots differ does
// the receiver send its bucket hashes, and only the buckets that differ come back (mesh/regsync.go).
//
// Two sets of leaves are used. DigestOf hashes what two registries must agree on (ID, UpdatedAt,
// Status, Alias): a replica may differ from its owner in the rest. FrameBuckets hashes entities
// completely, because it compares two copies of one machine's signed frame, which must be equal to
// the byte for the signature to verify.

// DigestBuckets is the number of buckets per machine.
const DigestBuckets = 64

// BucketOf is the bucket an entity falls into, the same on every machine.
func BucketOf(id entity.ID) int { return int(hash(string(id))) % DigestBuckets }

func buckets(ents []entity.Entity, leaf func(hashpkg.Hash, entity.Entity)) []string {
	sorted := make([]entity.Entity, 0, len(ents))
	for _, e := range ents {
		if e.Role != entity.RoleExt {
			sorted = append(sorted, e)
		}
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	hs := make([]hashpkg.Hash, DigestBuckets)
	for _, e := range sorted {
		b := BucketOf(e.ID)
		if hs[b] == nil {
			hs[b] = sha256.New()
		}
		leaf(hs[b], e)
	}
	out := make([]string, DigestBuckets) // "" for an empty bucket
	for i, h := range hs {
		if h != nil {
			out[i] = hex.EncodeToString(h.Sum(nil)[:12])
		}
	}
	return out
}

// DigestOf is the root for the given entities (all of one machine). Order does not matter.
func DigestOf(ents []entity.Entity) string {
	root := sha256.New()
	for _, b := range buckets(ents, func(h hashpkg.Hash, e entity.Entity) {
		var num [8]byte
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
	}) {
		root.Write([]byte(b))
		root.Write([]byte{0})
	}
	return hex.EncodeToString(root.Sum(nil)[:12])
}

// FrameBuckets are the bucket hashes over every field of the entities of one registry frame.
func FrameBuckets(ents []entity.Entity) []string {
	return buckets(ents, func(h hashpkg.Hash, e entity.Entity) {
		b, _ := json.Marshal(e)
		h.Write(b)
		h.Write([]byte{0})
	})
}

// Digests returns the digest of every machine this registry holds entities for.
func (r *Registry) Digests() map[string]string {
	m := r.digests()
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// DigestFor is the digest of one machine's entities as held here (the digest of nothing if none).
func (r *Registry) DigestFor(machine string) string {
	if d, ok := r.digests()[machine]; ok {
		return d
	}
	return emptyDigest
}

var emptyDigest = DigestOf(nil)

// digestCache holds every machine's digest for one snapshot. Anti-entropy asks for them every
// round on both sides; at 10,000 entities each computation sorts and hashes them all, which
// was most of an idle daemon's CPU (S10). Any change publishes a new snapshot, so the cache is
// exact.
type digestCache struct {
	snap *Snapshot
	m    map[string]string
}

func (r *Registry) digests() map[string]string {
	snap := r.Snapshot()
	if c := r.digestC.Load(); c != nil && c.snap == snap {
		return c.m
	}
	by := map[string][]entity.Entity{}
	for _, e := range snap.All() {
		by[e.Machine] = append(by[e.Machine], *e)
	}
	m := make(map[string]string, len(by))
	for k, ents := range by {
		m[k] = DigestOf(ents)
	}
	r.digestC.Store(&digestCache{snap: snap, m: m})
	return m
}
