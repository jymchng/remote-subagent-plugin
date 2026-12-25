package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// MachineTally is what the periodic jobs want to know of one machine's entities. RoleExt entities count in nothing but
// Any.
type MachineTally struct {
	Digest            string // see DigestOf
	Busy, Idle, Other int    // by status
	Any               int    // all entities, RoleExt included
}

// tally is the sums for one snapshot, kept by the parts of the snapshot they were made from.
//
// A snapshot shares every shard that did not change with the one before, and an entity's digest bucket is its shard
// modulo DigestBuckets. So after a write only the bucket of the entity that was written is hashed again, about 160 of
// 10,000 entities, and the sums are exact whichever way the snapshot came about.
type tally struct {
	snap    *Snapshot
	buckets [DigestBuckets]map[string]bucketTally
	m       map[string]MachineTally
}

type bucketTally struct {
	hash                   string // "": no entities that count
	busy, idle, other, any int
}

// Tally returns the sums per machine for the current snapshot. The map is shared: do not change it. While nothing
// changes it costs two loads.
func (r *Registry) Tally() map[string]MachineTally {
	snap := r.Snapshot()
	old := r.tally.Load()
	if old != nil && old.snap == snap {
		return old.m
	}
	t := &tally{snap: snap}
	for b := range t.buckets {
		if old != nil && sameShards(old.snap, snap, b) {
			t.buckets[b] = old.buckets[b]
		} else {
			t.buckets[b] = tallyBucket(snap, b)
		}
	}
	t.sum()
	r.tally.Store(t)
	return t.m
}

func sameShards(a, b *Snapshot, bucket int) bool {
	for i := bucket; i < nShards; i += DigestBuckets {
		if a.ids[i] != b.ids[i] {
			return false
		}
	}
	return true
}

func tallyBucket(s *Snapshot, bucket int) map[string]bucketTally {
	by := map[string][]*entity.Entity{}
	for i := bucket; i < nShards; i += DigestBuckets {
		if s.ids[i] != nil {
			for _, e := range s.ids[i].m {
				by[e.Machine] = append(by[e.Machine], e)
			}
		}
	}
	out := make(map[string]bucketTally, len(by))
	for m, ents := range by {
		t := bucketTally{any: len(ents)}
		ents = slices.DeleteFunc(ents, func(e *entity.Entity) bool { return e.Role == entity.RoleExt })
		slices.SortFunc(ents, func(a, b *entity.Entity) int { return strings.Compare(string(a.ID), string(b.ID)) })
		h := sha256.New()
		for _, e := range ents {
			digestLeaf(h, *e)
			switch e.Status {
			case entity.StatusBusy:
				t.busy++
			case entity.StatusIdle:
				t.idle++
			default:
				t.other++
			}
		}
		if len(ents) > 0 {
			t.hash = hex.EncodeToString(h.Sum(nil)[:12])
		}
		out[m] = t
	}
	return out
}

func (t *tally) sum() {
	t.m = map[string]MachineTally{}
	hashes := map[string]*[DigestBuckets]string{}
	for b, by := range t.buckets {
		for m, x := range by {
			s := t.m[m]
			s.Busy, s.Idle, s.Other, s.Any = s.Busy+x.busy, s.Idle+x.idle, s.Other+x.other, s.Any+x.any
			t.m[m] = s
			if hashes[m] == nil {
				hashes[m] = new([DigestBuckets]string)
			}
			hashes[m][b] = x.hash
		}
	}
	for m, h := range hashes {
		s := t.m[m]
		s.Digest = rootOf(h[:])
		t.m[m] = s
	}
}

// Each calls f with every entity, in no order, until it returns false: for periodic work, which has no use for All's
// copy and sort. The registry may be written to meanwhile; s does not change.
func (s *Snapshot) Each(f func(*entity.Entity) bool) {
	for _, sh := range s.ids {
		if sh == nil {
			continue
		}
		for _, e := range sh.m {
			if !f(e) {
				return
			}
		}
	}
}
