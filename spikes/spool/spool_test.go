// Spike W0-4: spool engine (PRD-09 P09-R9): >= 100k appends/s with group commit,
// p99 append < 5 ms, replay of 1M entries < 10 s.
//
// Candidates: bbolt (B+tree, one fsync per Update batch), pebble (LSM, WAL with sync
// commit pipeline), and a hand-rolled segment log (append + group fsync).
package spool

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	bolt "go.etcd.io/bbolt"
)

const msgSize = 512

// SPOOL_WRITERS x SPOOL_PER_WRITER appends per engine. Writers stand in for appends in
// flight at once (router shards, many senders); throughput is capped by in-flight / fsync.
var writers, perW = envInt("SPOOL_WRITERS", 16), envInt("SPOOL_PER_WRITER", 500)

func envInt(k string, d int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil && v > 0 {
		return v
	}
	return d
}

type appender interface {
	Append(key []byte, val []byte) error
	Close() error
}

// --- bbolt ----------------------------------------------------------------

type boltA struct{ db *bolt.DB }

func newBolt(dir string) appender {
	db, err := bolt.Open(filepath.Join(dir, "spool.db"), 0o600, &bolt.Options{NoGrowSync: false})
	if err != nil {
		panic(err)
	}
	db.MaxBatchSize = 1000
	db.MaxBatchDelay = time.Millisecond
	db.Update(func(tx *bolt.Tx) error { _, e := tx.CreateBucketIfNotExists([]byte("q")); return e })
	return &boltA{db}
}
func (b *boltA) Append(k, v []byte) error {
	return b.db.Batch(func(tx *bolt.Tx) error { return tx.Bucket([]byte("q")).Put(k, v) })
}
func (b *boltA) Close() error { return b.db.Close() }

// --- pebble ---------------------------------------------------------------

type pebA struct{ db *pebble.DB }

func newPebble(dir string) appender {
	db, err := pebble.Open(filepath.Join(dir, "p"), &pebble.Options{})
	if err != nil {
		panic(err)
	}
	return &pebA{db}
}
func (p *pebA) Append(k, v []byte) error { return p.db.Set(k, v, pebble.Sync) }
func (p *pebA) Close() error             { return p.db.Close() }

// --- segment log with group commit ----------------------------------------

type segA struct {
	mu      sync.Mutex
	f       *os.File
	pending []chan error
	buf     []byte
	kick    chan struct{}
	done    chan struct{}
}

func newSeg(dir string) appender {
	f, err := os.OpenFile(filepath.Join(dir, "seg.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		panic(err)
	}
	s := &segA{f: f, kick: make(chan struct{}, 1), done: make(chan struct{})}
	go s.loop()
	return s
}
func (s *segA) Append(k, v []byte) error {
	ch := make(chan error, 1)
	s.mu.Lock()
	var h [8]byte
	binary.BigEndian.PutUint32(h[:4], uint32(len(k)))
	binary.BigEndian.PutUint32(h[4:], uint32(len(v)))
	s.buf = append(append(append(s.buf, h[:]...), k...), v...)
	s.pending = append(s.pending, ch)
	s.mu.Unlock()
	select {
	case s.kick <- struct{}{}:
	default:
	}
	return <-ch
}
func (s *segA) loop() {
	for {
		select {
		case <-s.kick:
		case <-s.done:
			return
		}
		time.Sleep(200 * time.Microsecond) // group window
		s.mu.Lock()
		buf, pend := s.buf, s.pending
		s.buf, s.pending = nil, nil
		s.mu.Unlock()
		var err error
		if len(buf) > 0 {
			if _, err = s.f.Write(buf); err == nil {
				err = s.f.Sync()
			}
		}
		for _, c := range pend {
			c <- err
		}
	}
}
func (s *segA) Close() error { close(s.done); return s.f.Close() }

// --- harness --------------------------------------------------------------

func bench(t *testing.T, name string, mk func(string) appender) {
	dir := t.TempDir()
	a := mk(dir)
	defer a.Close()
	lat := make([]time.Duration, writers*perW)
	val := make([]byte, msgSize)
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perW; i++ {
				k := make([]byte, 16)
				binary.BigEndian.PutUint64(k, uint64(w))
				binary.BigEndian.PutUint64(k[8:], uint64(i))
				t0 := time.Now()
				if err := a.Append(k, val); err != nil {
					t.Error(err)
					return
				}
				lat[w*perW+i] = time.Since(t0)
			}
		}(w)
	}
	wg.Wait()
	el := time.Since(start)
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	n := len(lat)
	t.Logf("%-7s %d appends in %v = %.0f/s  p50=%v p99=%v max=%v", name, n, el.Round(time.Millisecond), float64(n)/el.Seconds(), lat[n/2], lat[n*99/100], lat[n-1])
}

func TestAppendThroughput(t *testing.T) {
	fs, _ := os.Stat(os.TempDir())
	_ = fs
	for _, e := range []struct {
		n  string
		mk func(string) appender
	}{{"bbolt", newBolt}, {"pebble", newPebble}, {"seglog", newSeg}} {
		e := e
		t.Run(e.n, func(t *testing.T) { bench(t, e.n, e.mk) })
	}
}

// Replay: write N entries, reopen, scan all. Target: 1M in < 10 s (P09-R10).
func TestReplay(t *testing.T) {
	const n = 1_000_000
	val := make([]byte, 256)

	t.Run("seglog", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "seg.log")
		f, _ := os.Create(p)
		var h [8]byte
		k := make([]byte, 16)
		bw := make([]byte, 0, 1<<20)
		for i := 0; i < n; i++ {
			binary.BigEndian.PutUint64(k[8:], uint64(i))
			binary.BigEndian.PutUint32(h[:4], 16)
			binary.BigEndian.PutUint32(h[4:], uint32(len(val)))
			bw = append(append(append(bw, h[:]...), k...), val...)
			if len(bw) > 900<<10 {
				f.Write(bw)
				bw = bw[:0]
			}
		}
		f.Write(bw)
		f.Sync()
		f.Close()
		t0 := time.Now()
		b, _ := os.ReadFile(p)
		cnt := 0
		for off := 0; off+8 <= len(b); {
			kl := int(binary.BigEndian.Uint32(b[off:]))
			vl := int(binary.BigEndian.Uint32(b[off+4:]))
			off += 8 + kl + vl
			cnt++
		}
		t.Logf("seglog replay %d entries (%d MiB): %v", cnt, len(b)>>20, time.Since(t0))
	})

	t.Run("bbolt", func(t *testing.T) {
		dir := t.TempDir()
		db, _ := bolt.Open(filepath.Join(dir, "s.db"), 0o600, nil)
		db.NoSync = true // bulk load only; replay speed is what is measured
		for c := 0; c < n/50000; c++ {
			db.Update(func(tx *bolt.Tx) error {
				b, _ := tx.CreateBucketIfNotExists([]byte("q"))
				b.FillPercent = 1.0
				k := make([]byte, 16)
				for i := 0; i < 50000; i++ {
					binary.BigEndian.PutUint64(k, uint64(c))
					binary.BigEndian.PutUint64(k[8:], uint64(i))
					b.Put(append([]byte(nil), k...), val)
				}
				return nil
			})
		}
		db.Close()
		t0 := time.Now()
		db, _ = bolt.Open(filepath.Join(dir, "s.db"), 0o600, &bolt.Options{ReadOnly: true})
		cnt := 0
		db.View(func(tx *bolt.Tx) error {
			return tx.Bucket([]byte("q")).ForEach(func(k, v []byte) error { cnt++; return nil })
		})
		db.Close()
		t0d := time.Since(t0)
		t.Logf("bbolt replay %d entries: %v", cnt, t0d)
	})

	t.Run("pebble", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "p")
		db, _ := pebble.Open(dir, &pebble.Options{})
		b := db.NewBatch()
		k := make([]byte, 16)
		for i := 0; i < n; i++ {
			binary.BigEndian.PutUint64(k[8:], uint64(i))
			b.Set(k, val, nil)
			if b.Len() > 8<<20 {
				db.Apply(b, pebble.NoSync)
				b = db.NewBatch()
			}
		}
		db.Apply(b, pebble.Sync)
		db.Close()
		t0 := time.Now()
		db, _ = pebble.Open(dir, &pebble.Options{})
		it, _ := db.NewIter(nil)
		cnt := 0
		for it.First(); it.Valid(); it.Next() {
			cnt++
		}
		it.Close()
		el := time.Since(t0)
		db.Close()
		t.Logf("pebble replay %d entries: %v", cnt, el)
	})
	fmt.Print()
}
