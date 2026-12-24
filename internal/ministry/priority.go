package ministry

import (
	"context"
	"sync"
)

// Priority controls upstream concurrency scheduling for a request.
// Interactive user traffic stays PriorityInteractive; batch directory scans
// opt into PriorityBackground so they yield to live users without starving.
type Priority int

const (
	PriorityInteractive Priority = iota
	PriorityBackground
)

type priorityKey struct{}

// WithPriority returns a context carrying the requested upstream priority.
func WithPriority(ctx context.Context, p Priority) context.Context {
	return context.WithValue(ctx, priorityKey{}, p)
}

// PriorityFromContext returns the request priority stored in ctx, defaulting
// to PriorityInteractive.
func PriorityFromContext(ctx context.Context) Priority {
	if ctx == nil {
		return PriorityInteractive
	}
	if p, ok := ctx.Value(priorityKey{}).(Priority); ok {
		return p
	}
	return PriorityInteractive
}

// maxConsecutiveHi limits how many queued interactive waiters may jump ahead
// of a waiting background request before one background request is granted.
const maxConsecutiveHi = 8

type semWaiter struct {
	prio    Priority
	ch      chan struct{}
	granted bool
}

// prioritySemaphore is a bounded 2-tier semaphore with strict context
// cancellation and bounded anti-starvation for background work.
type prioritySemaphore struct {
	max   int
	bgMax int

	mu            sync.Mutex
	inFlight      int
	bgInFlight    int
	consecutiveHi int
	hiQ           []*semWaiter
	loQ           []*semWaiter
}

func newPrioritySemaphore(max int) *prioritySemaphore {
	if max <= 0 {
		return nil
	}
	bgMax := max / 3
	if bgMax < 1 {
		bgMax = 1
	}
	if max >= 2 && bgMax >= max {
		bgMax = max - 1
	}
	return &prioritySemaphore{max: max, bgMax: bgMax}
}

func (s *prioritySemaphore) canGrantLocked(p Priority) bool {
	if s.inFlight >= s.max {
		return false
	}
	if p == PriorityBackground {
		if s.bgInFlight >= s.bgMax {
			return false
		}
		if len(s.hiQ) > 0 && s.consecutiveHi < maxConsecutiveHi {
			return false
		}
	} else if len(s.loQ) > 0 && s.bgInFlight < s.bgMax && s.consecutiveHi >= maxConsecutiveHi {
		// Honor anti-starvation on the fast path too.
		return false
	}
	return true
}

func (s *prioritySemaphore) acquire(ctx context.Context, p Priority) error {
	if s == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.mu.Lock()
	if s.canGrantLocked(p) {
		s.inFlight++
		if p == PriorityBackground {
			s.bgInFlight++
			s.consecutiveHi = 0
		} else if len(s.loQ) > 0 {
			s.consecutiveHi++
		}
		s.mu.Unlock()
		return nil
	}

	w := &semWaiter{prio: p, ch: make(chan struct{})}
	if p == PriorityBackground {
		s.loQ = append(s.loQ, w)
	} else {
		s.hiQ = append(s.hiQ, w)
	}
	s.mu.Unlock()

	select {
	case <-w.ch:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		if w.granted {
			// Dispatch handed us a slot concurrently with cancellation: return it.
			s.releaseLocked(p)
			s.mu.Unlock()
			return ctx.Err()
		}
		s.removeWaiterLocked(w)
		s.dispatchLocked()
		s.mu.Unlock()
		return ctx.Err()
	}
}

func (s *prioritySemaphore) release(p Priority) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.releaseLocked(p)
	s.mu.Unlock()
}

func (s *prioritySemaphore) releaseLocked(p Priority) {
	s.inFlight--
	if p == PriorityBackground {
		s.bgInFlight--
	}
	s.dispatchLocked()
}

func (s *prioritySemaphore) dispatchLocked() {
	for s.inFlight < s.max {
		// Anti-starvation: after maxConsecutiveHi interactive grants while
		// background work is waiting, let one background waiter proceed.
		if len(s.loQ) > 0 && s.bgInFlight < s.bgMax && (len(s.hiQ) == 0 || s.consecutiveHi >= maxConsecutiveHi) {
			w := s.loQ[0]
			s.loQ[0] = nil
			s.loQ = s.loQ[1:]
			w.granted = true
			s.inFlight++
			s.bgInFlight++
			s.consecutiveHi = 0
			close(w.ch)
			continue
		}
		if len(s.hiQ) > 0 {
			w := s.hiQ[0]
			s.hiQ[0] = nil
			s.hiQ = s.hiQ[1:]
			w.granted = true
			s.inFlight++
			if len(s.loQ) > 0 {
				s.consecutiveHi++
			}
			close(w.ch)
			continue
		}
		break
	}
}

func (s *prioritySemaphore) removeWaiterLocked(target *semWaiter) {
	q := &s.hiQ
	if target.prio == PriorityBackground {
		q = &s.loQ
	}
	list := *q
	for i, w := range list {
		if w == target {
			copy(list[i:], list[i+1:])
			list[len(list)-1] = nil
			*q = list[:len(list)-1]
			return
		}
	}
}
