// Package storage implements the page layer: a page file, a buffer pool with
// LRU eviction, a redo-only write-ahead log of page images, crash recovery,
// and page-level transactions with before-images for rollback.
package storage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
)

// File is the subset of *os.File the storage layer needs. MemFile implements
// it for in-memory databases and crash tests.
type File interface {
	io.ReaderAt
	io.WriterAt
	Sync() error
	Truncate(size int64) error
	Size() (int64, error)
	Close() error
}

// OSFile adapts *os.File to File.
type OSFile struct{ *os.File }

// Size returns the current file size.
func (f OSFile) Size() (int64, error) {
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// ErrLocked is returned when a database file is already open, here or in
// another process. Two buffer pools over one file would corrupt it.
var ErrLocked = errors.New("database is already open")

// OpenOSFile opens (creating if needed) a file for read/write and locks it.
func OpenOSFile(path string) (OSFile, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return OSFile{}, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return OSFile{}, fmt.Errorf("%s: %w", path, err)
	}
	return OSFile{f}, nil
}

// MemFile is an in-memory File. It distinguishes synced from unsynced bytes so
// tests can simulate a crash that loses everything written since the last
// Sync (see Crash).
type MemFile struct {
	mu     sync.Mutex
	data   []byte // current contents (what a reader sees)
	synced []byte // contents as of the last Sync
	closed bool
}

// NewMemFile returns an empty in-memory file.
func NewMemFile() *MemFile { return &MemFile{} }

// ReadAt implements io.ReaderAt.
func (m *MemFile) ReadAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if off >= int64(len(m.data)) {
		return 0, io.EOF
	}
	n := copy(p, m.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// WriteAt implements io.WriterAt.
func (m *MemFile) WriteAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return 0, os.ErrClosed
	}
	end := off + int64(len(p))
	if end > int64(len(m.data)) {
		grown := make([]byte, end)
		copy(grown, m.data)
		m.data = grown
	}
	copy(m.data[off:], p)
	return len(p), nil
}

// Sync marks the current contents durable.
func (m *MemFile) Sync() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.synced = append(m.synced[:0:0], m.data...)
	return nil
}

// Truncate changes the size of the file.
func (m *MemFile) Truncate(size int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if size <= int64(len(m.data)) {
		m.data = m.data[:size]
		return nil
	}
	grown := make([]byte, size)
	copy(grown, m.data)
	m.data = grown
	return nil
}

// Size returns the current size.
func (m *MemFile) Size() (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return int64(len(m.data)), nil
}

// Close marks the file closed; contents stay readable for reopening.
func (m *MemFile) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

// Crash simulates power loss: unsynced writes are discarded and the file can
// be opened again. If keepUnsynced is a non-negative number of bytes, that
// many bytes past the synced length are kept too (a torn write).
func (m *MemFile) Crash(keepUnsynced int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.data
	m.data = append([]byte(nil), m.synced...)
	if keepUnsynced > 0 && len(cur) > len(m.data) {
		end := min(len(m.data)+keepUnsynced, len(cur))
		m.data = append(m.data, cur[len(m.data):end]...)
	}
	m.closed = false
}

// Reopen clears the closed flag after Close so a test can open the same
// in-memory database again.
func (m *MemFile) Reopen() {
	m.mu.Lock()
	m.closed = false
	m.mu.Unlock()
}

// Bytes returns a copy of the current contents.
func (m *MemFile) Bytes() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]byte(nil), m.data...)
}
