// Package lock is a table-granularity lock manager for strict two-phase
// locking: shared (S) and exclusive (X) locks, S->X upgrades, waits with
// deadlock detection on the wait-for graph, and release of everything at
// commit or rollback.
package lock

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
)

// Mode is a lock mode.
type Mode uint8

// Lock modes.
const (
	Shared Mode = iota + 1
	Exclusive
)

func (m Mode) String() string {
	if m == Exclusive {
		return "X"
	}
	return "S"
}

// ErrDeadlock is returned to the transaction whose wait would close a cycle.
var ErrDeadlock = errors.New("deadlock detected; transaction must be rolled back")

type resource struct {
	holders map[uint64]Mode
	// queue holds waiting transactions in arrival order. A new request is
	// not granted past earlier waiters (no barging), which prevents a stream
	// of shared requests from starving an exclusive one.
	queue []uint64
}

func (r *resource) dequeue(txn uint64) {
	if i := slices.Index(r.queue, txn); i >= 0 {
		r.queue = slices.Delete(r.queue, i, i+1)
	}
}

// ahead returns the waiters queued before txn (all waiters if txn is not
// queued).
func (r *resource) ahead(txn uint64) []uint64 {
	if i := slices.Index(r.queue, txn); i >= 0 {
		return r.queue[:i]
	}
	return r.queue
}

// Manager grants and tracks locks. The zero value is not usable; call New.
type Manager struct {
	mu        sync.Mutex
	cond      *sync.Cond
	resources map[string]*resource
	held      map[uint64][]string // txn -> resources it holds
	waitsFor  map[uint64]string   // txn -> resource it is blocked on
	wantMode  map[uint64]Mode
}

// New returns an empty lock manager.
func New() *Manager {
	m := &Manager{
		resources: map[string]*resource{},
		held:      map[uint64][]string{},
		waitsFor:  map[uint64]string{},
		wantMode:  map[uint64]Mode{},
	}
	m.cond = sync.NewCond(&m.mu)
	return m
}

// grantable reports whether txn may take mode now: it must be compatible with
// every other holder, and a transaction that holds nothing yet must also be
// first in line. Upgrades by existing holders skip the queue.
func grantable(r *resource, txn uint64, mode Mode) bool {
	if _, holds := r.holders[txn]; !holds && len(r.ahead(txn)) > 0 {
		return false
	}
	for h, hm := range r.holders {
		if h == txn {
			continue
		}
		if mode == Exclusive || hm == Exclusive {
			return false
		}
	}
	return true
}

// Acquire blocks until txn holds name in at least mode. It fails with
// ErrDeadlock if waiting would deadlock, or with ctx's error if ctx ends.
func (m *Manager) Acquire(ctx context.Context, txn uint64, name string, mode Mode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.resources[name]
	if r == nil {
		r = &resource{holders: map[uint64]Mode{}}
		m.resources[name] = r
	}
	if cur, ok := r.holders[txn]; ok && cur >= mode {
		return nil
	}
	if ctx.Done() != nil {
		stop := context.AfterFunc(ctx, func() {
			m.mu.Lock()
			m.cond.Broadcast()
			m.mu.Unlock()
		})
		defer stop()
	}
	queued := false
	giveUp := func() {
		delete(m.waitsFor, txn)
		delete(m.wantMode, txn)
		if queued {
			r.dequeue(txn)
			m.cond.Broadcast() // others may have been waiting behind us
		}
		if len(r.holders) == 0 && len(r.queue) == 0 {
			delete(m.resources, name)
		}
	}
	for !grantable(r, txn, mode) {
		if !queued {
			r.queue = append(r.queue, txn)
			queued = true
		}
		m.waitsFor[txn] = name
		m.wantMode[txn] = mode
		if cycle := m.findCycle(txn); cycle != nil {
			giveUp()
			return fmt.Errorf("%w (cycle %v on %q)", ErrDeadlock, cycle, name)
		}
		if err := ctx.Err(); err != nil {
			giveUp()
			return fmt.Errorf("waiting for %s lock on %q: %w", mode, name, err)
		}
		m.cond.Wait()
	}
	delete(m.waitsFor, txn)
	delete(m.wantMode, txn)
	if queued {
		r.dequeue(txn)
		m.cond.Broadcast() // the next waiter in line may now proceed
	}
	if _, ok := r.holders[txn]; !ok {
		m.held[txn] = append(m.held[txn], name)
	}
	r.holders[txn] = max(r.holders[txn], mode)
	return nil
}

// blockers returns the transactions txn is waiting on.
func (m *Manager) blockers(txn uint64) []uint64 {
	name, ok := m.waitsFor[txn]
	if !ok {
		return nil
	}
	r := m.resources[name]
	mode := m.wantMode[txn]
	var out []uint64
	for h, hm := range r.holders {
		if h != txn && (mode == Exclusive || hm == Exclusive) {
			out = append(out, h)
		}
	}
	if _, holds := r.holders[txn]; !holds {
		for _, w := range r.ahead(txn) {
			if !slices.Contains(out, w) {
				out = append(out, w)
			}
		}
	}
	slices.Sort(out)
	return out
}

// findCycle looks for a wait-for path from start back to itself.
func (m *Manager) findCycle(start uint64) []uint64 {
	visited := map[uint64]bool{}
	var path []uint64
	var dfs func(t uint64) bool
	dfs = func(t uint64) bool {
		path = append(path, t)
		for _, b := range m.blockers(t) {
			if b == start {
				return true
			}
			if !visited[b] {
				visited[b] = true
				if dfs(b) {
					return true
				}
			}
		}
		path = path[:len(path)-1]
		return false
	}
	if dfs(start) {
		return path
	}
	return nil
}

// ReleaseAll drops every lock txn holds (end of transaction under strict 2PL).
func (m *Manager) ReleaseAll(txn uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, name := range m.held[txn] {
		r := m.resources[name]
		delete(r.holders, txn)
		if len(r.holders) == 0 && len(r.queue) == 0 {
			delete(m.resources, name)
		}
	}
	delete(m.held, txn)
	m.cond.Broadcast()
}

// Held returns the mode txn holds on name, or 0.
func (m *Manager) Held(txn uint64, name string) Mode {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.resources[name]; r != nil {
		return r.holders[txn]
	}
	return 0
}
