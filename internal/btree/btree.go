// Package btree implements a B+tree of byte-string keys and values stored in
// fixed-size pages. Leaves are linked left to right for range scans. The root
// page id never changes (a root split moves the old root's entries into two
// new children), so catalog entries that point at a root stay valid.
//
// Deletes remove the entry from its leaf without merging underfull nodes; empty
// leaves stay in the chain and are skipped by cursors. This is the same
// trade-off PostgreSQL's nbtree makes and keeps splits the only structural
// change.
package btree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/mananbatraa/sql-query-engine/internal/storage"
)

// Pager is the page access the tree needs; *storage.Tx implements it.
type Pager interface {
	ReadPage(pid storage.PageID, fn func([]byte) error) error
	WritePage(pid storage.PageID, data []byte) error
	AllocPage() (storage.PageID, error)
}

const (
	kindLeaf     byte = 1
	kindInternal byte = 2
	headerSize        = 7 // kind(1) | n(2) | next-or-child0(4)

	// MaxCellSize bounds key+value so at least four entries fit in a page,
	// which guarantees every split produces two valid nodes.
	MaxCellSize = (storage.PageSize-headerSize)/4 - 2*binary.MaxVarintLen16
	// MaxKeySize bounds keys separately because they are copied into
	// internal nodes.
	MaxKeySize = 512
)

// Errors.
var (
	ErrTooLarge = fmt.Errorf("btree: entry larger than %d bytes", MaxCellSize)
	ErrCorrupt  = errors.New("btree: corrupt page")
)

type node struct {
	leaf     bool
	keys     [][]byte
	vals     [][]byte         // leaf only
	children []storage.PageID // internal only; len(keys)+1
	next     storage.PageID   // leaf only: right sibling
}

// decode parses a page into a node. The page is copied once and keys and
// values are sub-slices of that copy, so decoding costs a handful of
// allocations regardless of the number of entries.
func decode(page []byte) (*node, error) {
	b := append([]byte(nil), page...)
	n := &node{}
	switch b[0] {
	case kindLeaf:
		n.leaf = true
	case kindInternal:
	default:
		return nil, fmt.Errorf("%w: kind %d", ErrCorrupt, b[0])
	}
	cnt := int(binary.BigEndian.Uint16(b[1:3]))
	ptr := storage.PageID(binary.BigEndian.Uint32(b[3:7]))
	p := b[headerSize:]
	readBytes := func() ([]byte, error) {
		l, k := binary.Uvarint(p)
		if k <= 0 || l > uint64(len(p)-k) {
			return nil, ErrCorrupt
		}
		out := p[k : k+int(l) : k+int(l)]
		p = p[k+int(l):]
		return out, nil
	}
	n.keys = make([][]byte, cnt)
	if n.leaf {
		n.next = ptr
		n.vals = make([][]byte, cnt)
	} else {
		n.children = make([]storage.PageID, cnt+1)
		n.children[0] = ptr
	}
	for i := range cnt {
		k, err := readBytes()
		if err != nil {
			return nil, err
		}
		n.keys[i] = k
		if n.leaf {
			v, err := readBytes()
			if err != nil {
				return nil, err
			}
			n.vals[i] = v
		} else {
			if len(p) < 4 {
				return nil, ErrCorrupt
			}
			n.children[i+1] = storage.PageID(binary.BigEndian.Uint32(p))
			p = p[4:]
		}
	}
	return n, nil
}

// rawStep inspects a page without decoding it. For an internal node it
// returns the child covering key; for a leaf it returns the value stored under
// key (copied) and whether it was found.
func rawStep(b []byte, key []byte) (leaf bool, child storage.PageID, val []byte, found bool, err error) {
	cnt := int(binary.BigEndian.Uint16(b[1:3]))
	ptr := storage.PageID(binary.BigEndian.Uint32(b[3:7]))
	p := b[headerSize:]
	next := func() ([]byte, bool) {
		l, k := binary.Uvarint(p)
		if k <= 0 || l > uint64(len(p)-k) {
			return nil, false
		}
		out := p[k : k+int(l)]
		p = p[k+int(l):]
		return out, true
	}
	switch b[0] {
	case kindInternal:
		child = ptr
		for range cnt {
			k, ok := next()
			if !ok || len(p) < 4 {
				return false, 0, nil, false, ErrCorrupt
			}
			if bytes.Compare(k, key) > 0 {
				return false, child, nil, false, nil
			}
			child = storage.PageID(binary.BigEndian.Uint32(p))
			p = p[4:]
		}
		return false, child, nil, false, nil
	case kindLeaf:
		for range cnt {
			k, ok := next()
			if !ok {
				return true, 0, nil, false, ErrCorrupt
			}
			v, ok := next()
			if !ok {
				return true, 0, nil, false, ErrCorrupt
			}
			switch c := bytes.Compare(k, key); {
			case c == 0:
				return true, 0, append([]byte(nil), v...), true, nil
			case c > 0:
				return true, 0, nil, false, nil
			}
		}
		return true, 0, nil, false, nil
	}
	return false, 0, nil, false, fmt.Errorf("%w: kind %d", ErrCorrupt, b[0])
}

func uvarintLen(x int) int {
	var buf [binary.MaxVarintLen64]byte
	return binary.PutUvarint(buf[:], uint64(x))
}

func (n *node) entrySize(i int) int {
	s := uvarintLen(len(n.keys[i])) + len(n.keys[i])
	if n.leaf {
		return s + uvarintLen(len(n.vals[i])) + len(n.vals[i])
	}
	return s + 4
}

func (n *node) size() int {
	s := headerSize
	for i := range n.keys {
		s += n.entrySize(i)
	}
	return s
}

func (n *node) encode() []byte {
	b := make([]byte, storage.PageSize)
	if n.leaf {
		b[0] = kindLeaf
		binary.BigEndian.PutUint32(b[3:7], uint32(n.next))
	} else {
		b[0] = kindInternal
		binary.BigEndian.PutUint32(b[3:7], uint32(n.children[0]))
	}
	binary.BigEndian.PutUint16(b[1:3], uint16(len(n.keys)))
	p := b[headerSize:headerSize]
	for i, k := range n.keys {
		p = binary.AppendUvarint(p, uint64(len(k)))
		p = append(p, k...)
		if n.leaf {
			p = binary.AppendUvarint(p, uint64(len(n.vals[i])))
			p = append(p, n.vals[i]...)
		} else {
			p = binary.BigEndian.AppendUint32(p, uint32(n.children[i+1]))
		}
	}
	return b
}

// Tree is a handle on one B+tree, bound to a transaction's pager.
type Tree struct {
	p    Pager
	root storage.PageID
}

// Create allocates an empty tree and returns its root page.
func Create(p Pager) (storage.PageID, error) {
	pid, err := p.AllocPage()
	if err != nil {
		return 0, err
	}
	if err := p.WritePage(pid, (&node{leaf: true}).encode()); err != nil {
		return 0, err
	}
	return pid, nil
}

// Open returns a handle on the tree rooted at root.
func Open(p Pager, root storage.PageID) *Tree { return &Tree{p: p, root: root} }

// Root returns the root page id.
func (t *Tree) Root() storage.PageID { return t.root }

func (t *Tree) load(pid storage.PageID) (*node, error) {
	var n *node
	err := t.p.ReadPage(pid, func(b []byte) error {
		var err error
		n, err = decode(b)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("btree page %d: %w", pid, err)
	}
	return n, nil
}

func (t *Tree) store(pid storage.PageID, n *node) error {
	return t.p.WritePage(pid, n.encode())
}

// childIndex returns which child of an internal node covers key: keys equal to
// a separator live in the right child.
func childIndex(n *node, key []byte) int {
	return sort.Search(len(n.keys), func(i int) bool { return bytes.Compare(n.keys[i], key) > 0 })
}

// leafIndex returns the first position whose key is >= key.
func leafIndex(n *node, key []byte) (int, bool) {
	i := sort.Search(len(n.keys), func(i int) bool { return bytes.Compare(n.keys[i], key) >= 0 })
	return i, i < len(n.keys) && bytes.Equal(n.keys[i], key)
}

func (t *Tree) findLeaf(key []byte) (*node, error) {
	pid := t.root
	for {
		var leaf bool
		var child storage.PageID
		err := t.p.ReadPage(pid, func(b []byte) error {
			if b[0] == kindLeaf {
				leaf = true
				return nil
			}
			var err error
			_, child, _, _, err = rawStep(b, key)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("btree page %d: %w", pid, err)
		}
		if leaf {
			return t.load(pid)
		}
		pid = child
	}
}

// Get returns the value stored under key. It searches pages in place
// without decoding them.
func (t *Tree) Get(key []byte) ([]byte, bool, error) {
	pid := t.root
	for {
		var leaf, found bool
		var child storage.PageID
		var val []byte
		err := t.p.ReadPage(pid, func(b []byte) error {
			var err error
			leaf, child, val, found, err = rawStep(b, key)
			return err
		})
		if err != nil {
			return nil, false, fmt.Errorf("btree page %d: %w", pid, err)
		}
		if leaf {
			return val, found, nil
		}
		pid = child
	}
}

// Put inserts or replaces key. It reports whether an existing value was
// replaced.
func (t *Tree) Put(key, val []byte) (bool, error) {
	return t.put(key, val, true)
}

// ErrExists is returned by Insert for a duplicate key.
var ErrExists = errors.New("btree: key exists")

// Insert adds key, failing with ErrExists if it is already present.
func (t *Tree) Insert(key, val []byte) error {
	_, err := t.put(key, val, false)
	return err
}

func (t *Tree) put(key, val []byte, replace bool) (bool, error) {
	if len(key) > MaxKeySize || len(key)+len(val) > MaxCellSize {
		return false, ErrTooLarge
	}
	// Descend without decoding internal nodes, remembering the path.
	var path []storage.PageID
	pid := t.root
	for {
		var leaf bool
		var child storage.PageID
		err := t.p.ReadPage(pid, func(b []byte) error {
			if b[0] == kindLeaf {
				leaf = true
				return nil
			}
			var err error
			_, child, _, _, err = rawStep(b, key)
			return err
		})
		if err != nil {
			return false, fmt.Errorf("btree page %d: %w", pid, err)
		}
		if leaf {
			break
		}
		path = append(path, pid)
		pid = child
	}
	n, err := t.load(pid)
	if err != nil {
		return false, err
	}
	replaced := false
	i, found := leafIndex(n, key)
	if found {
		if !replace {
			return false, ErrExists
		}
		n.vals[i] = append([]byte(nil), val...)
		replaced = true
	} else {
		n.keys = insertAt(n.keys, i, append([]byte(nil), key...))
		n.vals = insertAt(n.vals, i, append([]byte(nil), val...))
	}
	// Write back, splitting upward while nodes overflow.
	for {
		if n.size() <= storage.PageSize {
			return replaced, t.store(pid, n)
		}
		left, right, sep := splitNode(n)
		rightPID, err := t.p.AllocPage()
		if err != nil {
			return false, err
		}
		if left.leaf {
			right.next = left.next
			left.next = rightPID
		}
		if err := t.store(rightPID, right); err != nil {
			return false, err
		}
		if pid == t.root {
			// Root split: move the left half to a new page so the root id
			// stays stable, then make the root an internal node over both.
			leftPID, err := t.p.AllocPage()
			if err != nil {
				return false, err
			}
			if left.leaf {
				left.next = rightPID
			}
			if err := t.store(leftPID, left); err != nil {
				return false, err
			}
			root := &node{keys: [][]byte{sep}, children: []storage.PageID{leftPID, rightPID}}
			return replaced, t.store(t.root, root)
		}
		if err := t.store(pid, left); err != nil {
			return false, err
		}
		child := pid
		pid = path[len(path)-1]
		path = path[:len(path)-1]
		if n, err = t.load(pid); err != nil {
			return false, err
		}
		ci := slices.Index(n.children, child)
		if ci < 0 {
			return false, fmt.Errorf("%w: page %d is not a child of %d", ErrCorrupt, child, pid)
		}
		n.keys = insertAt(n.keys, ci, sep)
		n.children = insertAt(n.children, ci+1, rightPID)
	}
}

// splitNode divides an overfull node roughly in half by bytes.
func splitNode(n *node) (left, right *node, sep []byte) {
	total := n.size() - headerSize
	acc, mid := 0, 0
	for i := range n.keys {
		acc += n.entrySize(i)
		if acc >= total/2 {
			mid = i
			break
		}
	}
	if n.leaf {
		mid++ // left keeps [0, mid), right gets [mid, n)
		mid = min(max(mid, 1), len(n.keys)-1)
		left = &node{leaf: true, keys: n.keys[:mid:mid], vals: n.vals[:mid:mid], next: n.next}
		right = &node{leaf: true, keys: n.keys[mid:], vals: n.vals[mid:]}
		return left, right, append([]byte(nil), right.keys[0]...)
	}
	// Internal: keys[mid] moves up.
	mid = min(max(mid, 1), len(n.keys)-2)
	left = &node{keys: n.keys[:mid:mid], children: n.children[: mid+1 : mid+1]}
	right = &node{keys: n.keys[mid+1:], children: n.children[mid+1:]}
	return left, right, n.keys[mid]
}

func insertAt[T any](s []T, i int, v T) []T {
	s = append(s, v)
	copy(s[i+1:], s[i:])
	s[i] = v
	return s
}

// Delete removes key and reports whether it was present.
func (t *Tree) Delete(key []byte) (bool, error) {
	pid := t.root
	for {
		n, err := t.load(pid)
		if err != nil {
			return false, err
		}
		if !n.leaf {
			pid = n.children[childIndex(n, key)]
			continue
		}
		i, found := leafIndex(n, key)
		if !found {
			return false, nil
		}
		n.keys = append(n.keys[:i], n.keys[i+1:]...)
		n.vals = append(n.vals[:i], n.vals[i+1:]...)
		return true, t.store(pid, n)
	}
}

// Last returns the largest key and its value, or ok=false for an empty tree.
func (t *Tree) Last() (key, val []byte, ok bool, err error) {
	return t.lastIn(t.root)
}

func (t *Tree) lastIn(pid storage.PageID) ([]byte, []byte, bool, error) {
	n, err := t.load(pid)
	if err != nil {
		return nil, nil, false, err
	}
	if n.leaf {
		if len(n.keys) == 0 {
			return nil, nil, false, nil
		}
		i := len(n.keys) - 1
		return n.keys[i], n.vals[i], true, nil
	}
	// Right to left: trailing leaves may be empty after deletes.
	for i := len(n.children) - 1; i >= 0; i-- {
		k, v, ok, err := t.lastIn(n.children[i])
		if err != nil || ok {
			return k, v, ok, err
		}
	}
	return nil, nil, false, nil
}

// Height returns the number of levels (1 for a lone leaf).
func (t *Tree) Height() (int, error) {
	h, pid := 1, t.root
	for {
		n, err := t.load(pid)
		if err != nil {
			return 0, err
		}
		if n.leaf {
			return h, nil
		}
		h++
		pid = n.children[0]
	}
}

// Cursor iterates entries in key order. Entries are copied out of pages, so
// a cursor stays valid while the tree is modified (it may or may not observe
// the modification).
type Cursor struct {
	t    *Tree
	leaf *node
	i    int
	err  error
}

// Seek returns a cursor at the first entry with key >= key.
func (t *Tree) Seek(key []byte) *Cursor {
	c := &Cursor{t: t}
	n, err := t.findLeaf(key)
	if err != nil {
		c.err = err
		return c
	}
	c.leaf = n
	c.i, _ = leafIndex(n, key)
	c.settle()
	return c
}

// First returns a cursor at the smallest key.
func (t *Tree) First() *Cursor { return t.Seek(nil) }

// settle moves past exhausted leaves.
func (c *Cursor) settle() {
	for c.err == nil && c.leaf != nil && c.i >= len(c.leaf.keys) {
		if c.leaf.next == storage.InvalidPage {
			c.leaf = nil
			return
		}
		c.leaf, c.err = c.t.load(c.leaf.next)
		c.i = 0
	}
}

// Valid reports whether the cursor is positioned on an entry.
func (c *Cursor) Valid() bool { return c.err == nil && c.leaf != nil }

// Err returns the first error the cursor hit.
func (c *Cursor) Err() error { return c.err }

// Key returns the current key. The slice must not be modified.
func (c *Cursor) Key() []byte { return c.leaf.keys[c.i] }

// Value returns the current value. The slice must not be modified.
func (c *Cursor) Value() []byte { return c.leaf.vals[c.i] }

// Next advances the cursor.
func (c *Cursor) Next() {
	if !c.Valid() {
		return
	}
	c.i++
	c.settle()
}

// Check verifies structural invariants (sorted keys, separator bounds, leaf
// chain order) and returns the number of entries. Used by tests and fuzzing.
func (t *Tree) Check() (int, error) {
	count := 0
	var lastLeafKey []byte
	var walk func(pid storage.PageID, lo, hi []byte, depth int) (int, error)
	leafDepth := -1
	walk = func(pid storage.PageID, lo, hi []byte, depth int) (int, error) {
		n, err := t.load(pid)
		if err != nil {
			return 0, err
		}
		for i := 1; i < len(n.keys); i++ {
			if bytes.Compare(n.keys[i-1], n.keys[i]) >= 0 {
				return 0, fmt.Errorf("page %d: keys out of order", pid)
			}
		}
		for _, k := range n.keys {
			if (lo != nil && bytes.Compare(k, lo) < 0) || (hi != nil && bytes.Compare(k, hi) >= 0) {
				return 0, fmt.Errorf("page %d: key %x outside [%x, %x)", pid, k, lo, hi)
			}
		}
		if n.leaf {
			if leafDepth == -1 {
				leafDepth = depth
			} else if depth != leafDepth {
				return 0, fmt.Errorf("page %d: leaf at depth %d, want %d", pid, depth, leafDepth)
			}
			if len(n.keys) > 0 {
				if lastLeafKey != nil && bytes.Compare(lastLeafKey, n.keys[0]) >= 0 {
					return 0, fmt.Errorf("page %d: leaf chain out of order", pid)
				}
				lastLeafKey = n.keys[len(n.keys)-1]
			}
			return len(n.keys), nil
		}
		total := 0
		for i, c := range n.children {
			clo, chi := lo, hi
			if i > 0 {
				clo = n.keys[i-1]
			}
			if i < len(n.keys) {
				chi = n.keys[i]
			}
			k, err := walk(c, clo, chi, depth+1)
			if err != nil {
				return 0, err
			}
			total += k
		}
		return total, nil
	}
	count, err := walk(t.root, nil, nil, 0)
	if err != nil {
		return 0, err
	}
	// The leaf chain must visit the same number of entries.
	chain := 0
	for c := t.First(); c.Valid(); c.Next() {
		chain++
	}
	if chain != count {
		return 0, fmt.Errorf("leaf chain has %d entries, tree has %d", chain, count)
	}
	return count, nil
}
