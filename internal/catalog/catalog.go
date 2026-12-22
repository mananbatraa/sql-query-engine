// Package catalog stores table, index and statistics metadata in a system
// B+tree (rooted at page 1) and keeps an in-memory copy for planning.
package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/mananbatraa/sql-query-engine/internal/btree"
	"github.com/mananbatraa/sql-query-engine/internal/storage"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// Fixed pages.
const (
	MetaPage storage.PageID = 0
	RootPage storage.PageID = 1
)

const magic = "SQEDB\x00v1"

// Column describes a table column.
type Column struct {
	Name    string     `json:"name"`
	Type    types.Type `json:"type"`
	NotNull bool       `json:"not_null,omitempty"`
	Default string     `json:"default,omitempty"` // SQL text of the DEFAULT expression
	// Missing is the encoded value that rows stored before the column was
	// added (ALTER TABLE ADD COLUMN) read for it; empty means NULL. Keeping
	// it here makes ADD COLUMN ... DEFAULT x O(1): old rows are not rewritten.
	Missing []byte `json:"missing,omitempty"`
}

// Table describes a table. Rows live in a B+tree keyed by rowid.
type Table struct {
	Name       string         `json:"name"`
	Columns    []Column       `json:"columns"`
	Root       storage.PageID `json:"root"`
	RowIDCol   int            `json:"rowid_col"` // INTEGER PRIMARY KEY column that is the rowid, or -1
	PrimaryKey []int          `json:"primary_key,omitempty"`

	missing []types.Value // decoded Column.Missing, see prepare
}

// prepare decodes the columns' missing values.
func (t *Table) prepare() error {
	t.missing = make([]types.Value, len(t.Columns))
	for i, c := range t.Columns {
		if len(c.Missing) == 0 {
			continue
		}
		r, err := types.DecodeRow(c.Missing)
		if err != nil || len(r) != 1 {
			return fmt.Errorf("table %s column %s: bad missing value", t.Name, c.Name)
		}
		t.missing[i] = r[0]
	}
	return nil
}

// MissingValue is the value of column i for rows stored before it was added.
func (t *Table) MissingValue(i int) types.Value {
	if i < len(t.missing) {
		return t.missing[i]
	}
	return types.Null
}

// ColumnIndex returns the position of a column, or -1.
func (t *Table) ColumnIndex(name string) int {
	for i, c := range t.Columns {
		if c.Name == name {
			return i
		}
	}
	return -1
}

// Index describes a secondary index: a B+tree whose keys are the encoded
// column values followed by the rowid.
type Index struct {
	Name    string         `json:"name"`
	Table   string         `json:"table"`
	Columns []int          `json:"columns"`
	Unique  bool           `json:"unique,omitempty"`
	Root    storage.PageID `json:"root"`
	// Implicit marks indexes created for PRIMARY KEY / UNIQUE constraints.
	Implicit bool `json:"implicit,omitempty"`
}

// Stats are planner statistics collected by ANALYZE.
type Stats struct {
	Rows     int64   `json:"rows"`
	Pages    int64   `json:"pages"`
	Distinct []int64 `json:"distinct"` // per column
	Nulls    []int64 `json:"nulls"`    // per column
}

// Catalog is the in-memory view of the system tree. It is not synchronized;
// the engine serializes access with the catalog lock.
type Catalog struct {
	version uint64
	tables  map[string]*Table
	indexes map[string]*Index
	stats   map[string]*Stats
}

// Errors.
var (
	ErrExists   = errors.New("already exists")
	ErrNotFound = errors.New("does not exist")
)

// Bootstrap initializes an empty database: the meta page and the system tree.
func Bootstrap(tx *storage.Tx) error {
	pid, err := tx.AllocPage()
	if err != nil {
		return err
	}
	if pid != MetaPage {
		return fmt.Errorf("catalog: bootstrap on non-empty database (page %d)", pid)
	}
	meta := make([]byte, storage.PageSize)
	copy(meta, magic)
	if err := tx.WritePage(MetaPage, meta); err != nil {
		return err
	}
	root, err := btree.Create(tx)
	if err != nil {
		return err
	}
	if root != RootPage {
		return fmt.Errorf("catalog: system tree at page %d", root)
	}
	return nil
}

// Load reads the catalog from the system tree.
func Load(tx *storage.Tx) (*Catalog, error) {
	err := tx.ReadPage(MetaPage, func(b []byte) error {
		if string(b[:len(magic)]) != magic {
			return errors.New("not a database file (bad magic)")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	c := &Catalog{version: versions.Add(1), tables: map[string]*Table{}, indexes: map[string]*Index{}, stats: map[string]*Stats{}}
	tr := btree.Open(tx, RootPage)
	for cur := tr.First(); cur.Valid(); cur.Next() {
		k, v := string(cur.Key()), cur.Value()
		kind, name, _ := strings.Cut(k, ":")
		switch kind {
		case "t":
			t := &Table{}
			if err := json.Unmarshal(v, t); err != nil {
				return nil, fmt.Errorf("catalog entry %q: %w", k, err)
			}
			if err := t.prepare(); err != nil {
				return nil, err
			}
			c.tables[name] = t
		case "i":
			ix := &Index{}
			if err := json.Unmarshal(v, ix); err != nil {
				return nil, fmt.Errorf("catalog entry %q: %w", k, err)
			}
			c.indexes[name] = ix
		case "s":
			st := &Stats{}
			if err := json.Unmarshal(v, st); err != nil {
				return nil, fmt.Errorf("catalog entry %q: %w", k, err)
			}
			c.stats[name] = st
		}
	}
	return c, nil
}

// versions numbers catalog states across every Catalog in the process, so a
// catalog reloaded after a rollback never reuses the version of the state it
// replaced.
var versions atomic.Uint64

// Version identifies the current contents of the catalog. It changes with
// every schema or statistics change; a plan is only valid for the version it
// was built from.
func (c *Catalog) Version() uint64 { return c.version }

func (c *Catalog) changed() { c.version = versions.Add(1) }

// Table returns a table by name.
func (c *Catalog) Table(name string) (*Table, error) {
	t, ok := c.tables[name]
	if !ok {
		return nil, fmt.Errorf("table %s %w", name, ErrNotFound)
	}
	return t, nil
}

// Tables returns all tables sorted by name.
func (c *Catalog) Tables() []*Table {
	out := make([]*Table, 0, len(c.tables))
	for _, t := range c.tables {
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b *Table) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Index returns an index by name.
func (c *Catalog) Index(name string) (*Index, bool) {
	ix, ok := c.indexes[name]
	return ix, ok
}

// TableIndexes returns a table's indexes sorted by name.
func (c *Catalog) TableIndexes(table string) []*Index {
	var out []*Index
	for _, ix := range c.indexes {
		if ix.Table == table {
			out = append(out, ix)
		}
	}
	slices.SortFunc(out, func(a, b *Index) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Stats returns ANALYZE statistics for a table, or nil.
func (c *Catalog) Stats(table string) *Stats { return c.stats[table] }

func put(tx *storage.Tx, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = btree.Open(tx, RootPage).Put([]byte(key), b)
	return err
}

func del(tx *storage.Tx, key string) error {
	_, err := btree.Open(tx, RootPage).Delete([]byte(key))
	return err
}

// CreateTable allocates the table's tree and records it.
func (c *Catalog) CreateTable(tx *storage.Tx, t *Table) error {
	c.changed()
	if _, ok := c.tables[t.Name]; ok {
		return fmt.Errorf("table %s %w", t.Name, ErrExists)
	}
	root, err := btree.Create(tx)
	if err != nil {
		return err
	}
	t.Root = root
	if err := t.prepare(); err != nil {
		return err
	}
	if err := put(tx, "t:"+t.Name, t); err != nil {
		return err
	}
	c.tables[t.Name] = t
	return nil
}

// DropTable removes a table, its indexes and stats. Pages are not reclaimed.
func (c *Catalog) DropTable(tx *storage.Tx, name string) error {
	c.changed()
	if _, ok := c.tables[name]; !ok {
		return fmt.Errorf("table %s %w", name, ErrNotFound)
	}
	for _, ix := range c.TableIndexes(name) {
		if err := c.DropIndex(tx, ix.Name); err != nil {
			return err
		}
	}
	if err := del(tx, "t:"+name); err != nil {
		return err
	}
	if err := del(tx, "s:"+name); err != nil {
		return err
	}
	delete(c.tables, name)
	delete(c.stats, name)
	return nil
}

// AddColumn appends a column to a table. missing is the value rows already
// stored read for it.
func (c *Catalog) AddColumn(tx *storage.Tx, table string, col Column, missing types.Value) error {
	c.changed()
	old, ok := c.tables[table]
	if !ok {
		return fmt.Errorf("table %s %w", table, ErrNotFound)
	}
	if old.ColumnIndex(col.Name) >= 0 {
		return fmt.Errorf("column %s.%s %w", table, col.Name, ErrExists)
	}
	if !missing.IsNull() {
		col.Missing = types.EncodeRow(nil, types.Row{missing})
	}
	// Copy-on-write so plans built against the old definition stay valid.
	t := *old
	t.Columns = append(append([]Column(nil), old.Columns...), col)
	if err := t.prepare(); err != nil {
		return err
	}
	if err := put(tx, "t:"+table, &t); err != nil {
		return err
	}
	c.tables[table] = &t
	return nil
}

// RenameColumn renames column i of a table. Indexes and stats refer to
// columns by position, so nothing else changes.
func (c *Catalog) RenameColumn(tx *storage.Tx, table string, i int, name string) error {
	c.changed()
	old, ok := c.tables[table]
	if !ok {
		return fmt.Errorf("table %s %w", table, ErrNotFound)
	}
	if old.ColumnIndex(name) >= 0 {
		return fmt.Errorf("column %s.%s %w", table, name, ErrExists)
	}
	t := *old
	t.Columns = append([]Column(nil), old.Columns...)
	t.Columns[i].Name = name
	if err := put(tx, "t:"+table, &t); err != nil {
		return err
	}
	c.tables[table] = &t
	return nil
}

// RenameTable renames a table and repoints its indexes and stats. Index
// names (including generated ones like t_pkey) are kept.
func (c *Catalog) RenameTable(tx *storage.Tx, from, to string) error {
	c.changed()
	old, ok := c.tables[from]
	if !ok {
		return fmt.Errorf("table %s %w", from, ErrNotFound)
	}
	if _, ok := c.tables[to]; ok {
		return fmt.Errorf("table %s %w", to, ErrExists)
	}
	for _, ix := range c.TableIndexes(from) {
		nix := *ix
		nix.Table = to
		if err := put(tx, "i:"+ix.Name, &nix); err != nil {
			return err
		}
		c.indexes[ix.Name] = &nix
	}
	t := *old
	t.Name = to
	if err := del(tx, "t:"+from); err != nil {
		return err
	}
	if err := put(tx, "t:"+to, &t); err != nil {
		return err
	}
	delete(c.tables, from)
	c.tables[to] = &t
	if st, ok := c.stats[from]; ok {
		if err := del(tx, "s:"+from); err != nil {
			return err
		}
		if err := put(tx, "s:"+to, st); err != nil {
			return err
		}
		delete(c.stats, from)
		c.stats[to] = st
	}
	return nil
}

// CreateIndex allocates the index tree and records it. The caller fills it.
func (c *Catalog) CreateIndex(tx *storage.Tx, ix *Index) error {
	c.changed()
	if _, ok := c.indexes[ix.Name]; ok {
		return fmt.Errorf("index %s %w", ix.Name, ErrExists)
	}
	root, err := btree.Create(tx)
	if err != nil {
		return err
	}
	ix.Root = root
	if err := put(tx, "i:"+ix.Name, ix); err != nil {
		return err
	}
	c.indexes[ix.Name] = ix
	return nil
}

// DropIndex removes an index.
func (c *Catalog) DropIndex(tx *storage.Tx, name string) error {
	c.changed()
	if _, ok := c.indexes[name]; !ok {
		return fmt.Errorf("index %s %w", name, ErrNotFound)
	}
	if err := del(tx, "i:"+name); err != nil {
		return err
	}
	delete(c.indexes, name)
	return nil
}

// SetStats records ANALYZE results.
func (c *Catalog) SetStats(tx *storage.Tx, table string, st *Stats) error {
	c.changed()
	if err := put(tx, "s:"+table, st); err != nil {
		return err
	}
	c.stats[table] = st
	return nil
}
