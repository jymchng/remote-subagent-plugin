package spawn

import (
	"container/list"
	"context"
	"sync"
)

// fifoSem is a counting semaphore that grants slots strictly in arrival order, so a burst
// of spawns is served fairly (PRD-11 P11-R3). A waiter that gives up (ctx done) leaves the
// queue without losing a slot.
type fifoSem struct {
	mu      sync.Mutex
	free    int
	waiters list.List // of chan struct{}
}

func newFifoSem(n int) *fifoSem { return &fifoSem{free: n} }

func (s *fifoSem) acquire(ctx context.Context) error {
	s.mu.Lock()
	if s.free > 0 && s.waiters.Len() == 0 {
		s.free--
		s.mu.Unlock()
		return nil
	}
	ch := make(chan struct{})
	el := s.waiters.PushBack(ch)
	s.mu.Unlock()

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		select {
		case <-ch: // granted while we were giving up: pass the slot on
			s.mu.Unlock()
			s.release()
		default:
			s.waiters.Remove(el)
			s.mu.Unlock()
		}
		return ctx.Err()
	}
}

func (s *fifoSem) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if front := s.waiters.Front(); front != nil {
		s.waiters.Remove(front)
		close(front.Value.(chan struct{}))
		return
	}
	s.free++
}
