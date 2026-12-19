package storage

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"
)

func page(b byte) []byte { return bytes.Repeat([]byte{b}, PageSize) }

func readByte(t *testing.T, tx *Tx, pid PageID) byte {
	t.Helper()
	var out byte
	if err := tx.ReadPage(pid, func(b []byte) error { out = b[0]; return nil }); err != nil {
		t.Fatal(err)
	}
	return out
}

func openMem(t *testing.T, data, wal *MemFile, opts Options) *Store {
	t.Helper()
	data.Reopen()
	wal.Reopen()
	s, _, err := Open(data, wal, opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCommitSurvivesCrash(t *testing.T) {
	data, wal := NewMemFile(), NewMemFile()
	s := openMem(t, data, wal, Options{CheckpointBytes: -1})
	tx := s.Begin()
	for i := range 5 {
		pid, err := tx.AllocPage()
		if err != nil || pid != PageID(i) {
			t.Fatalf("alloc %d: %v", pid, err)
		}
		if err := tx.WritePage(pid, page(byte('a'+i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// An uncommitted transaction that is in flight at the crash.
	tx2 := s.Begin()
	if err := tx2.WritePage(1, page('Z')); err != nil {
		t.Fatal(err)
	}
	s.Abandon()
	data.Crash(-1)
	wal.Crash(-1)

	s = openMem(t, data, wal, Options{})
	rec := s.Recovery()
	if rec.CommittedTxns != 1 || rec.PagesReplayed != 5 {
		t.Fatalf("recovery: %+v", rec)
	}
	if s.NumPages() != 5 {
		t.Fatalf("pages %d", s.NumPages())
	}
	tx = s.Begin()
	for i := range 5 {
		if got := readByte(t, tx, PageID(i)); got != byte('a'+i) {
			t.Fatalf("page %d = %c", i, got)
		}
	}
	// Recovery checkpointed and truncated the log.
	if sz, _ := wal.Size(); sz != 0 {
		t.Fatalf("wal not truncated: %d", sz)
	}
}

func TestTornWALTail(t *testing.T) {
	data, wal := NewMemFile(), NewMemFile()
	s := openMem(t, data, wal, Options{CheckpointBytes: -1})
	tx := s.Begin()
	pid, _ := tx.AllocPage()
	_ = tx.WritePage(pid, page('1'))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	committed, _ := wal.Size()
	// Second transaction's log write is torn: keep every prefix length.
	tx = s.Begin()
	_ = tx.WritePage(pid, page('2'))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	full := wal.Bytes()
	s.Abandon()
	for cut := committed; cut <= int64(len(full)); cut += 997 {
		d2 := NewMemFile()
		w2 := NewMemFile()
		_, _ = d2.WriteAt(data.Bytes(), 0)
		_, _ = w2.WriteAt(full[:cut], 0)
		s2, _, err := Open(d2, w2, Options{})
		if err != nil {
			t.Fatalf("cut %d: %v", cut, err)
		}
		want := byte('1')
		if cut == int64(len(full)) {
			want = '2'
		}
		if got := readByte(t, s2.Begin(), pid); got != want {
			t.Fatalf("cut %d: page = %c want %c", cut, got, want)
		}
	}
	// A flipped byte inside the second transaction is detected by the CRC.
	bad := append([]byte(nil), full...)
	bad[committed+100] ^= 0xff
	d3, w3 := NewMemFile(), NewMemFile()
	_, _ = d3.WriteAt(data.Bytes(), 0)
	_, _ = w3.WriteAt(bad, 0)
	s3, _, err := Open(d3, w3, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := readByte(t, s3.Begin(), pid); got != '1' {
		t.Fatalf("corrupt record applied: %c", got)
	}
}

func TestRollbackAndStatementRollback(t *testing.T) {
	s := openMem(t, NewMemFile(), NewMemFile(), Options{})
	tx := s.Begin()
	pid, _ := tx.AllocPage()
	_ = tx.WritePage(pid, page('a'))
	_ = tx.Commit()

	tx = s.Begin()
	_ = tx.WritePage(pid, page('b'))
	tx.BeginStatement()
	_ = tx.WritePage(pid, page('c'))
	p2, _ := tx.AllocPage()
	_ = tx.WritePage(p2, page('d'))
	tx.RollbackStatement()
	if got := readByte(t, tx, pid); got != 'b' {
		t.Fatalf("after statement rollback: %c", got)
	}
	if got := readByte(t, tx, p2); got != 0 {
		t.Fatalf("allocated page after statement rollback: %d", got)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got := readByte(t, s.Begin(), pid); got != 'a' {
		t.Fatalf("after rollback: %c", got)
	}
	if err := tx.Commit(); !errors.Is(err, ErrTxDone) {
		t.Fatalf("commit after rollback: %v", err)
	}
}

func TestConflictingWritersRejected(t *testing.T) {
	s := openMem(t, NewMemFile(), NewMemFile(), Options{})
	tx := s.Begin()
	pid, _ := tx.AllocPage()
	_ = tx.Commit()
	a, b := s.Begin(), s.Begin()
	if err := a.WritePage(pid, page('a')); err != nil {
		t.Fatal(err)
	}
	if err := b.WritePage(pid, page('b')); !errors.Is(err, ErrConflict) {
		t.Fatalf("second writer: %v", err)
	}
}

// TestNoStealUnderPressure dirties more pages than the pool holds in one
// transaction: the pool must grow instead of writing uncommitted pages to the
// data file, then shrink again after commit.
func TestNoStealUnderPressure(t *testing.T) {
	data, wal := NewMemFile(), NewMemFile()
	s := openMem(t, data, wal, Options{PoolPages: 8, CheckpointBytes: -1})
	tx := s.Begin()
	for i := range 40 {
		pid, _ := tx.AllocPage()
		_ = tx.WritePage(pid, page(byte(i)))
	}
	if sz, _ := data.Size(); sz != 0 {
		t.Fatalf("uncommitted pages reached the data file (%d bytes)", sz)
	}
	if st := s.Stats(); st.PoolFrames != 40 {
		t.Fatalf("pool frames %d", st.PoolFrames)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Touching pages after commit lets the pool shrink back to capacity.
	tx = s.Begin()
	for i := range 40 {
		if got := readByte(t, tx, PageID(i)); got != byte(i) {
			t.Fatalf("page %d = %d", i, got)
		}
	}
	if st := s.Stats(); st.PoolFrames > 8 || st.Evictions == 0 {
		t.Fatalf("pool did not shrink: %+v", st)
	}
}

func TestCheckpointWithOpenTransaction(t *testing.T) {
	data, wal := NewMemFile(), NewMemFile()
	s := openMem(t, data, wal, Options{CheckpointBytes: -1})
	tx := s.Begin()
	pid, _ := tx.AllocPage()
	_ = tx.WritePage(pid, page('a'))
	_ = tx.Commit()
	open := s.Begin()
	_ = open.WritePage(pid, page('x'))
	if err := s.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if sz, _ := wal.Size(); sz != 0 {
		t.Fatal("wal not truncated")
	}
	// The data file holds the committed version, not the open transaction's.
	if b := data.Bytes(); b[0] != 'a' {
		t.Fatalf("data file has %c", b[0])
	}
	s.Abandon()
	data.Crash(-1)
	wal.Crash(-1)
	s = openMem(t, data, wal, Options{})
	if got := readByte(t, s.Begin(), pid); got != 'a' {
		t.Fatalf("after crash %c", got)
	}
}

func TestOSFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	open := func() *Store {
		d, err := OpenOSFile(filepath.Join(dir, "db"))
		if err != nil {
			t.Fatal(err)
		}
		w, err := OpenOSFile(filepath.Join(dir, "db-wal"))
		if err != nil {
			t.Fatal(err)
		}
		s, _, err := Open(d, w, Options{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	tx := s.Begin()
	pid, _ := tx.AllocPage()
	_ = tx.WritePage(pid, page('q'))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	if got := readByte(t, s.Begin(), pid); got != 'q' {
		t.Fatalf("got %c", got)
	}
}
