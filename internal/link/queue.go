package link

import (
	"context"
	"sync"
	"time"
)

// classQueue is a bounded FIFO of encoded frames for one traffic class. It is bounded in frames
// and in bytes (a frame may be up to 16 MiB, so a frame count alone is not a memory bound).
type classQueue struct {
	mu       sync.Mutex
	buf      []*[]byte
	head, n  int
	bytes    int
	maxN     int
	maxBytes int
	space    chan struct{} // closed (and replaced) when a pop makes room
}

func newClassQueue(maxN, maxBytes int) *classQueue {
	return &classQueue{buf: make([]*[]byte, min(maxN, 64)), maxN: maxN, maxBytes: maxBytes}
}

func (q *classQueue) fits(size int) bool {
	return q.n < q.maxN && (q.n == 0 || q.bytes+size <= q.maxBytes)
}

func (q *classQueue) put(b *[]byte) {
	if q.n == len(q.buf) {
		nb := make([]*[]byte, min(2*len(q.buf), q.maxN))
		for i := 0; i < q.n; i++ {
			nb[i] = q.buf[(q.head+i)%len(q.buf)]
		}
		q.buf, q.head = nb, 0
	}
	q.buf[(q.head+q.n)%len(q.buf)] = b
	q.n++
	q.bytes += len(*b)
}

func (q *classQueue) tryPush(b *[]byte) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.fits(len(*b)) {
		return false
	}
	q.put(b)
	return true
}

// push blocks until there is room, the timeout passes (ErrBusy), ctx ends, or done closes
// (errConnDone).
func (q *classQueue) push(ctx context.Context, done <-chan struct{}, timeout time.Duration, b *[]byte) error {
	var timer *time.Timer
	for {
		q.mu.Lock()
		if q.fits(len(*b)) {
			q.put(b)
			q.mu.Unlock()
			if timer != nil {
				timer.Stop()
			}
			return nil
		}
		if q.space == nil {
			q.space = make(chan struct{})
		}
		ch := q.space
		q.mu.Unlock()
		if timer == nil {
			timer = time.NewTimer(timeout)
		}
		select {
		case <-ch:
		case <-timer.C:
			return ErrBusy
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-done:
			timer.Stop()
			return errConnDone
		}
	}
}

func (q *classQueue) pop() *[]byte {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.n == 0 {
		return nil
	}
	b := q.buf[q.head]
	q.buf[q.head] = nil
	q.head = (q.head + 1) % len(q.buf)
	q.n--
	q.bytes -= len(*b)
	if q.space != nil {
		close(q.space)
		q.space = nil
	}
	return b
}

func (q *classQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.n
}

// drain returns every queued buffer to the pool.
func (q *classQueue) drain() {
	for {
		b := q.pop()
		if b == nil {
			return
		}
		putBuf(b)
	}
}
