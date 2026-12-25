package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// Persistence (PRD-07 P07-R8). The registry writes what a restarted daemon needs to carry on:
// this machine's own entities, every tombstone, and the hybrid-clock high-water mark. Replicas of
// other machines are not saved; they arrive again from the owners within one heartbeat.
//
// The file is JSON, written to a temporary file and renamed, so a crash leaves the old file or the
// new one, never half of one. The first line of defence for a bad file is to fail soft: Load moves
// it aside and the daemon starts empty (the spawner's Reconcile rebuilds own entities from
// `claude agents`), because a registry that stops the daemon starting is worse than a lost one.

// persisted is the on-disk form.
type persisted struct {
	V        int             `json:"v"`
	Machine  string          `json:"machine"`
	Clock    int64           `json:"clock"`         // hybrid-clock high-water mark
	Inc      uint64          `json:"inc,omitempty"` // this machine's incarnation when it was saved (P07-R8)
	Entities []entity.Entity `json:"entities"`
	Tombs    []persistedTomb `json:"tombstones,omitempty"`
	Saved    int64           `json:"saved,omitempty"`
}

type persistedTomb struct {
	ID  entity.ID `json:"id"`
	Ver int64     `json:"ver"`
	At  int64     `json:"at"` // unix millis when removed
}

// ErrCorrupt is returned (wrapped) by Load when the file was unreadable and was moved aside.
var ErrCorrupt = errors.New("registry: persisted state is corrupt")

// Save writes the persistent part of the registry to path, atomically.
func (r *Registry) Save(path string) error {
	r.mu.Lock()
	p := persisted{V: 1, Machine: r.machine, Clock: r.clk.peek(), Inc: r.inc, Saved: r.now().UnixMilli()}
	for _, e := range r.snap.Load().All() {
		if e.Machine == r.machine && e.Role != entity.RoleExt {
			p.Entities = append(p.Entities, *e)
		}
	}
	for id, t := range r.tombs {
		p.Tombs = append(p.Tombs, persistedTomb{ID: id, Ver: t.ver, At: t.at.UnixMilli()})
	}
	r.mu.Unlock()
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".registry-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op after a successful rename
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Load restores what Save wrote into an EMPTY registry. A missing file is not an error. A file that
// cannot be read or does not describe this machine is moved to path+".corrupt-<unixmillis>" and an
// error wrapping ErrCorrupt is returned; the registry is left empty and usable.
func (r *Registry) Load(path string) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var p persisted
	if err := json.Unmarshal(b, &p); err != nil || p.V != 1 || p.Machine != r.machine {
		aside := fmt.Sprintf("%s.corrupt-%d", path, time.Now().UnixMilli())
		if rerr := os.Rename(path, aside); rerr != nil {
			_ = os.Remove(path)
		}
		if err == nil {
			err = fmt.Errorf("version %d, machine %q", p.V, p.Machine)
		}
		return fmt.Errorf("%w: moved aside to %s: %v", ErrCorrupt, aside, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clk.observe(p.Clock, r.now())
	// a restarted daemon is a new incarnation: it announces a higher one than its last run did, so
	// peers drop any frame still in flight from the old run (P07-R8)
	if p.Inc+1 > r.inc {
		r.inc = p.Inc + 1
	}
	for _, t := range p.Tombs {
		r.tombs[t.ID] = tomb{ver: t.Ver, at: time.UnixMilli(t.At)}
	}
	next := clone(r.snap.Load())
	for _, e := range p.Entities {
		if e.Machine != r.machine || e.ID == "" {
			continue
		}
		if e.Alias != "" {
			if holder, ok := next.aliasHolder(e.Alias); ok && holder != e.ID {
				e.Alias = ""
			}
		}
		e.Incarnation = r.inc
		cp := e
		_, existed := next.Get(e.ID)
		next.setID(e.ID, &cp, existed)
		if e.Alias != "" {
			next.setAlias(e.Alias, e.ID)
		}
		delete(r.tombs, e.ID)
	}
	r.publish(next)
	for _, e := range p.Entities { // a watcher needs one to look at the snapshot; more than fit are dropped
		if cur, ok := next.Get(e.ID); ok {
			r.notify(Event{Kind: Added, Entity: *cur})
		}
	}
	return nil
}

// AutoSave saves to path whenever the registry changes (coalesced to at most one write per
// `every`) and once more when ctx ends or the returned stop function is called. It returns after
// the first save has been attempted; errors go to onErr (may be nil).
func (r *Registry) AutoSave(path string, every time.Duration, onErr func(error)) (stop func()) {
	ev, cancel := r.Watch()
	done, quit := make(chan struct{}), make(chan struct{})
	var once sync.Once
	save := func() {
		if err := r.Save(path); err != nil && onErr != nil {
			onErr(err)
		}
	}
	save()
	go func() {
		defer close(done)
		t := time.NewTimer(time.Hour)
		t.Stop()
		dirty := false
		for {
			select {
			case <-quit:
				if dirty {
					save()
				}
				return
			case e, ok := <-ev:
				if !ok {
					return
				}
				if e.Entity.Machine == r.machine && !dirty {
					dirty = true
					t.Reset(every)
				}
			case <-t.C:
				if dirty {
					dirty = false
					save()
				}
			}
		}
	}()
	return func() {
		once.Do(func() {
			close(quit)
			<-done
			cancel()
			save() // the final state, whatever the watcher missed
		})
	}
}
