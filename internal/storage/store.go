package storage

import (
	"container/list"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

// PageSize is the size of every page in the data file and buffer pool.
const PageSize = 4096

// PageID identifies a page by its index in the data file. Page 0 is the
// database meta page, so 0 doubles as "no page" in tree pointers.
type PageID uint32

// InvalidPage is the "no page" sentinel.
const InvalidPage PageID = 0

// Options configures a Store.
type Options struct {
	// PoolPages is the buffer pool capacity in pages (default 1024 = 4 MiB).
	// The pool grows past it only when every frame is pinned or holds
	// uncommitted changes (no-steal), and shrinks back as frames free up.
	PoolPages int
	// CheckpointBytes triggers a checkpoint after a commit once the WAL is
	// larger than this (default 8 MiB). Zero means the default; negative
	// disables automatic checkpoints.
	CheckpointBytes int64
}

func (o Options) withDefaults() Options {
	if o.PoolPages <= 0 {
		o.PoolPages = 1024
	}
	if o.PoolPages < 8 {
		o.PoolPages = 8
	}
	if o.CheckpointBytes == 0 {
		o.CheckpointBytes = 8 << 20
	}
	return o
}

// Stats are cumulative buffer pool and log counters.
type Stats struct {
	Hits, Misses, Evictions, PageWrites uint64
	Commits, Rollbacks, Checkpoints     uint64
	WALBytes                            int64
	PoolFrames, PoolCapacity            int
	DataPages                           uint32
}

type frame struct {
	id    PageID
	data  []byte
	pins  int
	dirty bool
	// owner is the id of the transaction holding uncommitted changes to this
	// page, 0 if none. Owned frames are never evicted (no-steal).
	owner uint64
	// before is the last committed content while owner != 0.
	before []byte
	elem   *list.Element // position in lru while pins == 0
}

// Store is the page manager: data file, buffer pool, WAL and transactions.
type Store struct {
	opts Options

	mu       sync.Mutex
	data     File
	wal      *WAL
	frames   map[PageID]*frame
	lru      *list.List // unpinned frames, front = most recently used
	numPages uint32
	nextTx   atomic.Uint64
	closed   bool

	walMu sync.Mutex // serializes WAL writes and checkpoints

	hits, misses, evictions, pageWrites atomic.Uint64
	commits, rollbacks, checkpoints     atomic.Uint64

	recovery RecoveryStats
}

// Open opens a store over a data file and a WAL file, replaying committed
// transactions from the WAL first. isNew reports an empty database.
func Open(data, wal File, opts Options) (s *Store, isNew bool, err error) {
	opts = opts.withDefaults()
	w, err := openWAL(wal)
	if err != nil {
		return nil, false, err
	}
	s = &Store{
		opts:   opts,
		data:   data,
		wal:    w,
		frames: make(map[PageID]*frame),
		lru:    list.New(),
	}
	// Redo: apply committed page images straight to the data file.
	st, err := w.recover(func(pid PageID, page []byte) error {
		_, err := data.WriteAt(page, int64(pid)*PageSize)
		return err
	})
	if err != nil {
		return nil, false, fmt.Errorf("recovery: %w", err)
	}
	s.recovery = st
	if st.LogBytesBefore > 0 {
		if err := data.Sync(); err != nil {
			return nil, false, err
		}
		if err := w.reset(); err != nil {
			return nil, false, err
		}
	}
	size, err := data.Size()
	if err != nil {
		return nil, false, err
	}
	s.numPages = uint32((size + PageSize - 1) / PageSize)
	s.nextTx.Store(1)
	return s, s.numPages == 0, nil
}

// Recovery returns what crash recovery did when the store was opened.
func (s *Store) Recovery() RecoveryStats { return s.recovery }

// NumPages returns the number of pages in the database.
func (s *Store) NumPages() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.numPages
}

// Stats returns a snapshot of the counters.
func (s *Store) Stats() Stats {
	s.mu.Lock()
	frames, pages := len(s.frames), s.numPages
	s.mu.Unlock()
	s.walMu.Lock()
	walBytes := s.wal.Size()
	s.walMu.Unlock()
	return Stats{
		Hits: s.hits.Load(), Misses: s.misses.Load(), Evictions: s.evictions.Load(),
		PageWrites: s.pageWrites.Load(), Commits: s.commits.Load(), Rollbacks: s.rollbacks.Load(),
		Checkpoints: s.checkpoints.Load(), WALBytes: walBytes,
		PoolFrames: frames, PoolCapacity: s.opts.PoolPages, DataPages: pages,
	}
}

// ErrClosed is returned after Close.
var ErrClosed = errors.New("storage: store is closed")

// fetch returns the pinned frame for pid. Caller holds s.mu.
func (s *Store) fetch(pid PageID) (*frame, error) {
	if s.closed {
		return nil, ErrClosed
	}
	if uint32(pid) >= s.numPages {
		return nil, fmt.Errorf("storage: page %d out of range (%d pages)", pid, s.numPages)
	}
	if f, ok := s.frames[pid]; ok {
		s.hits.Add(1)
		s.pin(f)
		return f, nil
	}
	s.misses.Add(1)
	f, err := s.newFrame(pid)
	if err != nil {
		return nil, err
	}
	n, err := s.data.ReadAt(f.data, int64(pid)*PageSize)
	if err != nil && !errors.Is(err, io.EOF) {
		s.dropFrame(f)
		return nil, fmt.Errorf("storage: read page %d: %w", pid, err)
	}
	clear(f.data[n:]) // pages past EOF read as zeros
	return f, nil
}

// newFrame makes room and registers a pinned, zeroed frame. Caller holds s.mu.
func (s *Store) newFrame(pid PageID) (*frame, error) {
	var buf []byte
	if len(s.frames) >= s.opts.PoolPages {
		victim, err := s.evict()
		if err != nil {
			return nil, err
		}
		if victim != nil {
			buf = victim.data
			clear(buf)
		}
	}
	if buf == nil {
		buf = make([]byte, PageSize)
	}
	f := &frame{id: pid, data: buf, pins: 1}
	s.frames[pid] = f
	return f, nil
}

// evict removes the least recently used evictable frame, writing it back if
// dirty. It returns nil when no frame can be evicted (the pool then grows).
func (s *Store) evict() (*frame, error) {
	for e := s.lru.Back(); e != nil; e = e.Prev() {
		f := e.Value.(*frame)
		if f.owner != 0 {
			continue
		}
		if f.dirty {
			// Safe under the WAL rule: an unowned dirty frame holds committed
			// content whose page image is already durable in the log.
			if err := s.writePage(f.id, f.data); err != nil {
				return nil, err
			}
		}
		s.lru.Remove(e)
		delete(s.frames, f.id)
		s.evictions.Add(1)
		return f, nil
	}
	return nil, nil
}

func (s *Store) dropFrame(f *frame) {
	if f.elem != nil {
		s.lru.Remove(f.elem)
	}
	delete(s.frames, f.id)
}

func (s *Store) writePage(pid PageID, data []byte) error {
	if _, err := s.data.WriteAt(data, int64(pid)*PageSize); err != nil {
		return fmt.Errorf("storage: write page %d: %w", pid, err)
	}
	s.pageWrites.Add(1)
	return nil
}

func (s *Store) pin(f *frame) {
	if f.pins == 0 && f.elem != nil {
		s.lru.Remove(f.elem)
		f.elem = nil
	}
	f.pins++
}

func (s *Store) unpin(f *frame) {
	f.pins--
	if f.pins == 0 {
		f.elem = s.lru.PushFront(f)
		// Shrink back toward capacity once frames become evictable again.
		for len(s.frames) > s.opts.PoolPages {
			v, err := s.evict()
			if err != nil || v == nil {
				break
			}
		}
	}
}

// Checkpoint writes every dirty page to the data file, fsyncs it and
// truncates the WAL. Pages with uncommitted changes are written as their last
// committed version, so a checkpoint never blocks on open transactions.
func (s *Store) Checkpoint() error {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkpointLocked()
}

func (s *Store) checkpointLocked() error {
	if s.closed {
		return ErrClosed
	}
	for _, f := range s.frames {
		if !f.dirty {
			continue
		}
		img := f.data
		if f.owner != 0 {
			img = f.before
		}
		if err := s.writePage(f.id, img); err != nil {
			return err
		}
		if f.owner == 0 {
			f.dirty = false
		}
	}
	// Extend the file to cover allocated pages so NumPages survives reopen.
	if size, err := s.data.Size(); err == nil && size < int64(s.numPages)*PageSize {
		if err := s.data.Truncate(int64(s.numPages) * PageSize); err != nil {
			return err
		}
	}
	if err := s.data.Sync(); err != nil {
		return err
	}
	if err := s.wal.reset(); err != nil {
		return err
	}
	s.checkpoints.Add(1)
	return nil
}

// Close checkpoints and closes the files. Open transactions must be finished.
func (s *Store) Close() error {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	err := s.checkpointLocked()
	s.closed = true
	if e := s.data.Close(); err == nil {
		err = e
	}
	if e := s.wal.f.Close(); err == nil {
		err = e
	}
	return err
}

// Abandon closes the files without writing anything, like a process crash.
// Tests use it to exercise recovery.
func (s *Store) Abandon() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	_ = s.data.Close()
	_ = s.wal.f.Close()
}

// ---------------------------------------------------------------------------
// Transactions
// ---------------------------------------------------------------------------

// Tx is a page-level transaction. It is not safe for concurrent use; logical
// isolation between transactions comes from the lock manager above this layer.
type Tx struct {
	s     *Store
	id    uint64
	owned []*frame
	stmt  map[PageID][]byte // page contents at statement start, nil outside one
	done  bool
}

// Errors returned by transactions.
var (
	ErrTxDone   = errors.New("storage: transaction already finished")
	ErrConflict = errors.New("storage: page has uncommitted changes from another transaction")
)

// Begin starts a transaction.
func (s *Store) Begin() *Tx {
	return &Tx{s: s, id: s.nextTx.Add(1)}
}

// ID returns the transaction id.
func (tx *Tx) ID() uint64 { return tx.id }

// Dirty reports whether the transaction has modified any page.
func (tx *Tx) Dirty() bool { return len(tx.owned) > 0 }

// ReadPage calls fn with the current content of a page. fn must not retain
// or modify the slice.
func (tx *Tx) ReadPage(pid PageID, fn func([]byte) error) error {
	if tx.done {
		return ErrTxDone
	}
	s := tx.s
	s.mu.Lock()
	f, err := s.fetch(pid)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	err = fn(f.data)
	s.mu.Lock()
	s.unpin(f)
	s.mu.Unlock()
	return err
}

// WritePage replaces the content of a page.
func (tx *Tx) WritePage(pid PageID, data []byte) error {
	if tx.done {
		return ErrTxDone
	}
	if len(data) != PageSize {
		return fmt.Errorf("storage: page write of %d bytes", len(data))
	}
	s := tx.s
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.fetch(pid)
	if err != nil {
		return err
	}
	defer s.unpin(f)
	return tx.writeFrame(f, data)
}

func (tx *Tx) writeFrame(f *frame, data []byte) error {
	switch f.owner {
	case tx.id:
	case 0:
		f.owner = tx.id
		f.before = append([]byte(nil), f.data...)
		tx.owned = append(tx.owned, f)
	default:
		return ErrConflict
	}
	if tx.stmt != nil {
		if _, ok := tx.stmt[f.id]; !ok {
			tx.stmt[f.id] = append([]byte(nil), f.data...)
		}
	}
	copy(f.data, data)
	f.dirty = true
	return nil
}

// AllocPage appends a new zeroed page owned by the transaction. Page
// allocation itself is not transactional: a rolled-back allocation leaves a
// zeroed page behind.
func (tx *Tx) AllocPage() (PageID, error) {
	if tx.done {
		return 0, ErrTxDone
	}
	s := tx.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ErrClosed
	}
	pid := PageID(s.numPages)
	s.numPages++
	f, err := s.newFrame(pid)
	if err != nil {
		s.numPages--
		return 0, err
	}
	defer s.unpin(f)
	f.owner = tx.id
	f.before = make([]byte, PageSize)
	f.dirty = true
	tx.owned = append(tx.owned, f)
	if tx.stmt != nil {
		tx.stmt[pid] = make([]byte, PageSize)
	}
	return pid, nil
}

// BeginStatement starts a statement-level savepoint: RollbackStatement undoes
// every page change made after it without ending the transaction.
func (tx *Tx) BeginStatement() { tx.stmt = make(map[PageID][]byte) }

// EndStatement releases the statement savepoint.
func (tx *Tx) EndStatement() { tx.stmt = nil }

// RollbackStatement restores pages to their content at BeginStatement.
func (tx *Tx) RollbackStatement() {
	if tx.stmt == nil {
		return
	}
	s := tx.s
	s.mu.Lock()
	for _, f := range tx.owned {
		if img, ok := tx.stmt[f.id]; ok {
			copy(f.data, img)
		}
	}
	s.mu.Unlock()
	tx.stmt = nil
}

// Commit makes the transaction's changes durable: page images and a commit
// record are appended to the WAL and fsynced before Commit returns.
func (tx *Tx) Commit() error {
	if tx.done {
		return ErrTxDone
	}
	tx.done = true
	s := tx.s
	if len(tx.owned) == 0 {
		return nil
	}
	s.walMu.Lock()
	defer s.walMu.Unlock()
	s.mu.Lock()
	for _, f := range tx.owned {
		s.wal.appendRecord(walRecPage, tx.id, f.id, f.data)
	}
	s.mu.Unlock()
	s.wal.appendRecord(walRecCommit, tx.id, 0, nil)
	if err := s.wal.flush(); err != nil {
		s.wal.discard()
		tx.rollbackFrames()
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range tx.owned {
		f.owner = 0
		f.before = nil
	}
	tx.owned = nil
	s.commits.Add(1)
	if s.opts.CheckpointBytes > 0 && s.wal.Size() > s.opts.CheckpointBytes {
		return s.checkpointLocked()
	}
	return nil
}

// Rollback discards the transaction's changes.
func (tx *Tx) Rollback() error {
	if tx.done {
		return ErrTxDone
	}
	tx.done = true
	tx.rollbackFrames()
	tx.s.rollbacks.Add(1)
	return nil
}

func (tx *Tx) rollbackFrames() {
	s := tx.s
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range tx.owned {
		copy(f.data, f.before)
		f.owner = 0
		f.before = nil
		// Still dirty: the restored image may differ from the data file if
		// the page was committed-but-unflushed before this transaction.
	}
	tx.owned = nil
	if len(s.frames) > s.opts.PoolPages {
		for len(s.frames) > s.opts.PoolPages {
			if v, err := s.evict(); err != nil || v == nil {
				break
			}
		}
	}
}
