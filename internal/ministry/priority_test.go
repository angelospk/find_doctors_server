package ministry

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPrioritySemaphore_InteractivePreemptsAndBgCapped(t *testing.T) {
	sem := newPrioritySemaphore(3) // bgMax = 1
	if sem.bgMax != 1 {
		t.Fatalf("bgMax = %d, want 1", sem.bgMax)
	}
	ctx := context.Background()

	// Background takes its single allowed slot.
	if err := sem.acquire(ctx, PriorityBackground); err != nil {
		t.Fatal(err)
	}

	// Second background call must wait even though total capacity has 2 free slots.
	bg2Acquired := make(chan struct{})
	go func() {
		if err := sem.acquire(ctx, PriorityBackground); err != nil {
			return
		}
		close(bg2Acquired)
		sem.release(PriorityBackground)
	}()

	select {
	case <-bg2Acquired:
		t.Fatal("background exceeded bgMax")
	case <-time.After(30 * time.Millisecond):
	}

	// Interactive calls still immediately get the remaining 2 slots.
	if err := sem.acquire(ctx, PriorityInteractive); err != nil {
		t.Fatal(err)
	}
	if err := sem.acquire(ctx, PriorityInteractive); err != nil {
		t.Fatal(err)
	}

	// Queue one interactive and verify it goes before queued background when a slot frees.
	order := make(chan string, 2)
	hiRecorded := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := sem.acquire(ctx, PriorityInteractive); err != nil {
			return
		}
		order <- "hi"
		close(hiRecorded)
		sem.release(PriorityInteractive)
	}()

	time.Sleep(20 * time.Millisecond)
	sem.release(PriorityBackground)
	// Wait until the granted interactive waiter has recorded its grant before
	// freeing more slots, otherwise the background waiter may be scheduled and
	// record first even though interactive was granted first.
	<-hiRecorded
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-bg2Acquired:
			order <- "bg"
		case <-time.After(500 * time.Millisecond):
		}
	}()

	sem.release(PriorityInteractive)
	sem.release(PriorityInteractive)
	wg.Wait()
	close(order)

	var got []string
	for s := range order {
		got = append(got, s)
	}
	if len(got) != 2 || got[0] != "hi" || got[1] != "bg" {
		t.Fatalf("grant order = %v, want [hi bg]", got)
	}
}

func TestPrioritySemaphore_AntiStarvation(t *testing.T) {
	sem := newPrioritySemaphore(2) // bgMax = 1
	ctx := context.Background()

	// Fill all slots with interactive.
	if err := sem.acquire(ctx, PriorityInteractive); err != nil {
		t.Fatal(err)
	}
	if err := sem.acquire(ctx, PriorityInteractive); err != nil {
		t.Fatal(err)
	}

	// Queue 1 background waiter.
	bgDone := make(chan struct{})
	go func() {
		if err := sem.acquire(ctx, PriorityBackground); err == nil {
			close(bgDone)
			sem.release(PriorityBackground)
		}
	}()
	time.Sleep(20 * time.Millisecond)

	// Keep interactive queue continuously busy; background must still run after maxConsecutiveHi.
	var hiGranted atomic.Int32
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := sem.acquire(ctx, PriorityInteractive); err != nil {
					return
				}
				hiGranted.Add(1)
				time.Sleep(2 * time.Millisecond)
				sem.release(PriorityInteractive)
			}
		}()
	}

	// Release initial two slots so contention proceeds.
	sem.release(PriorityInteractive)
	sem.release(PriorityInteractive)

	select {
	case <-bgDone:
	case <-time.After(2 * time.Second):
		close(stop)
		wg.Wait()
		t.Fatalf("background starved under interactive load (hiGranted=%d)", hiGranted.Load())
	}
	close(stop)
	wg.Wait()
}

func TestPrioritySemaphore_CancelRaceNoLeak(t *testing.T) {
	sem := newPrioritySemaphore(2)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			prio := PriorityInteractive
			if i%3 == 0 {
				prio = PriorityBackground
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i%5+1)*time.Millisecond)
			defer cancel()
			if err := sem.acquire(ctx, prio); err == nil {
				time.Sleep(2 * time.Millisecond)
				sem.release(prio)
			} else if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()

	sem.mu.Lock()
	defer sem.mu.Unlock()
	if sem.inFlight != 0 || sem.bgInFlight != 0 || len(sem.hiQ) != 0 || len(sem.loQ) != 0 {
		t.Fatalf("leaked semaphore state: inFlight=%d bgInFlight=%d hiQ=%d loQ=%d", sem.inFlight, sem.bgInFlight, len(sem.hiQ), len(sem.loQ))
	}
}
