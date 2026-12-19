package lock

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestSharedCompatibleExclusiveBlocks(t *testing.T) {
	m := New()
	ctx := context.Background()
	if err := m.Acquire(ctx, 1, "t", Shared); err != nil {
		t.Fatal(err)
	}
	if err := m.Acquire(ctx, 2, "t", Shared); err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() { got <- m.Acquire(ctx, 3, "t", Exclusive) }()
	select {
	case err := <-got:
		t.Fatalf("X granted while S held: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	m.ReleaseAll(1)
	m.ReleaseAll(2)
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("X never granted")
	}
	if m.Held(3, "t") != Exclusive {
		t.Fatal("not held")
	}
}

func TestUpgradeAndReentry(t *testing.T) {
	m := New()
	ctx := context.Background()
	for _, mode := range []Mode{Shared, Shared, Exclusive, Shared} {
		if err := m.Acquire(ctx, 1, "t", mode); err != nil {
			t.Fatal(err)
		}
	}
	if m.Held(1, "t") != Exclusive {
		t.Fatal("upgrade lost")
	}
	m.ReleaseAll(1)
	if m.Held(1, "t") != 0 {
		t.Fatal("still held")
	}
}

func TestDeadlockDetected(t *testing.T) {
	m := New()
	ctx := context.Background()
	_ = m.Acquire(ctx, 1, "a", Exclusive)
	_ = m.Acquire(ctx, 2, "b", Exclusive)
	var wg sync.WaitGroup
	wg.Add(1)
	var err1 error
	go func() {
		defer wg.Done()
		err1 = m.Acquire(ctx, 1, "b", Exclusive) // waits for 2
		m.ReleaseAll(1)
	}()
	time.Sleep(50 * time.Millisecond)
	err2 := m.Acquire(ctx, 2, "a", Exclusive) // closes the cycle
	if !errors.Is(err2, ErrDeadlock) {
		t.Fatalf("want deadlock, got %v", err2)
	}
	m.ReleaseAll(2) // victim aborts; txn 1 proceeds
	wg.Wait()
	if err1 != nil {
		t.Fatalf("survivor: %v", err1)
	}
}

func TestUpgradeDeadlock(t *testing.T) {
	// Two readers both upgrading is the classic conversion deadlock.
	m := New()
	ctx := context.Background()
	_ = m.Acquire(ctx, 1, "t", Shared)
	_ = m.Acquire(ctx, 2, "t", Shared)
	done := make(chan error, 1)
	go func() { done <- m.Acquire(ctx, 1, "t", Exclusive) }()
	time.Sleep(50 * time.Millisecond)
	if err := m.Acquire(ctx, 2, "t", Exclusive); !errors.Is(err, ErrDeadlock) {
		t.Fatalf("want deadlock, got %v", err)
	}
	m.ReleaseAll(2)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestContextCancelStopsWait(t *testing.T) {
	m := New()
	_ = m.Acquire(context.Background(), 1, "t", Exclusive)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := m.Acquire(ctx, 2, "t", Shared); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

// TestNoBargingPastExclusiveWaiter: once an X request is queued, later S
// requests wait behind it instead of starving it.
func TestNoBargingPastExclusiveWaiter(t *testing.T) {
	m := New()
	ctx := context.Background()
	_ = m.Acquire(ctx, 1, "t", Shared)
	xDone := make(chan error, 1)
	go func() { xDone <- m.Acquire(ctx, 2, "t", Exclusive) }()
	time.Sleep(30 * time.Millisecond)
	sDone := make(chan error, 1)
	go func() { sDone <- m.Acquire(ctx, 3, "t", Shared) }()
	time.Sleep(30 * time.Millisecond)
	select {
	case err := <-sDone:
		t.Fatalf("shared request barged past a queued exclusive request (%v)", err)
	default:
	}
	m.ReleaseAll(1)
	if err := <-xDone; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-sDone:
		t.Fatalf("shared granted while exclusive held (%v)", err)
	case <-time.After(30 * time.Millisecond):
	}
	m.ReleaseAll(2)
	if err := <-sDone; err != nil {
		t.Fatal(err)
	}
}

// TestUpgradeSkipsQueue: a holder upgrading S->X is not blocked by waiters
// queued behind it, otherwise every upgrade would deadlock with them.
func TestUpgradeSkipsQueue(t *testing.T) {
	m := New()
	ctx := context.Background()
	_ = m.Acquire(ctx, 1, "t", Shared)
	waiter := make(chan error, 1)
	go func() { waiter <- m.Acquire(ctx, 2, "t", Exclusive) }()
	time.Sleep(30 * time.Millisecond)
	if err := m.Acquire(ctx, 1, "t", Exclusive); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	m.ReleaseAll(1)
	if err := <-waiter; err != nil {
		t.Fatal(err)
	}
}
