package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/mananbatraa/sql-query-engine/internal/btree"
	"github.com/mananbatraa/sql-query-engine/internal/catalog"
	"github.com/mananbatraa/sql-query-engine/internal/exec"
	"github.com/mananbatraa/sql-query-engine/internal/plan"
	"github.com/mananbatraa/sql-query-engine/internal/sql"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// ConstraintError reports a NOT NULL, UNIQUE or PRIMARY KEY violation.
type ConstraintError struct{ Msg string }

func (e *ConstraintError) Error() string { return e.Msg }

func (s *Session) runInsert(ctx context.Context, t *txn, st *sql.Insert) (*Result, error) {
	tbl, err := t.cat.Table(st.Table)
	if err != nil {
		return nil, err
	}
	positions := make([]int, 0, len(tbl.Columns))
	if len(st.Columns) == 0 {
		for i := range tbl.Columns {
			positions = append(positions, i)
		}
	} else {
		seen := map[int]bool{}
		for _, name := range st.Columns {
			i := tbl.ColumnIndex(name)
			if i < 0 {
				return nil, fmt.Errorf("column %q of table %s does not exist", name, tbl.Name)
			}
			if seen[i] {
				return nil, fmt.Errorf("column %q specified more than once", name)
			}
			seen[i] = true
			positions = append(positions, i)
		}
	}
	ectx := s.execCtx(ctx, t)
	p := s.planner(t, ectx)
	var source []types.Row
	if st.Select != nil {
		q, err := p.PlanSelect(st.Select)
		if err != nil {
			return nil, err
		}
		if len(q.Names) != len(positions) {
			return nil, fmt.Errorf("INSERT has %d target columns but SELECT returns %d", len(positions), len(q.Names))
		}
		it, err := exec.Build(ectx, q.Root)
		if err != nil {
			return nil, err
		}
		if source, err = exec.Run(it); err != nil {
			return nil, err
		}
	} else {
		for _, exprs := range st.Rows {
			if len(exprs) != len(positions) {
				return nil, fmt.Errorf("INSERT has %d target columns but %d values", len(positions), len(exprs))
			}
			row := make(types.Row, len(exprs))
			for i, e := range exprs {
				if row[i], err = p.EvalConst(e); err != nil {
					return nil, err
				}
			}
			source = append(source, row)
		}
	}
	defaults, err := s.defaults(p, tbl)
	if err != nil {
		return nil, err
	}
	for _, src := range source {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		row := make(types.Row, len(tbl.Columns))
		copy(row, defaults)
		for i, pos := range positions {
			row[pos] = src[i]
		}
		if err := s.insertRow(t, tbl, row, nil); err != nil {
			return nil, err
		}
	}
	n := int64(len(source))
	return &Result{RowsAffected: n, Tag: fmt.Sprintf("INSERT %d", n)}, nil
}

func (s *Session) defaults(p *plan.Planner, tbl *catalog.Table) (types.Row, error) {
	row := make(types.Row, len(tbl.Columns))
	for i, c := range tbl.Columns {
		if c.Default == "" {
			continue
		}
		e, err := sql.ParseExpr(c.Default)
		if err != nil {
			return nil, fmt.Errorf("default for %s: %w", c.Name, err)
		}
		if row[i], err = p.EvalConst(e); err != nil {
			return nil, fmt.Errorf("default for %s: %w", c.Name, err)
		}
	}
	return row, nil
}

// prepareRow coerces values to column types and checks NOT NULL.
func prepareRow(tbl *catalog.Table, row types.Row) error {
	for i, c := range tbl.Columns {
		v, err := types.Coerce(row[i], c.Type)
		if err != nil {
			return fmt.Errorf("column %s: %w", c.Name, err)
		}
		row[i] = v
		if v.IsNull() && c.NotNull && i != tbl.RowIDCol {
			return &ConstraintError{fmt.Sprintf("NOT NULL constraint failed: %s.%s", tbl.Name, c.Name)}
		}
	}
	return nil
}

func (s *Session) allocRowID(t *txn, tbl *catalog.Table) (int64, error) {
	next, ok := t.nextRowID[tbl.Name]
	if !ok {
		k, _, found, err := btree.Open(t.st, tbl.Root).Last()
		if err != nil {
			return 0, err
		}
		next = 1
		if found {
			last, err := types.DecodeRowIDKey(k)
			if err != nil {
				return 0, err
			}
			if last == math.MaxInt64 {
				return 0, errors.New("rowid space exhausted")
			}
			next = last + 1
		}
	}
	if next == math.MaxInt64 {
		return 0, errors.New("rowid space exhausted")
	}
	t.nextRowID[tbl.Name] = next + 1
	return next, nil
}

func (s *Session) noteRowID(t *txn, tbl *catalog.Table, id int64) {
	if next, ok := t.nextRowID[tbl.Name]; ok && id >= next && id < math.MaxInt64 {
		t.nextRowID[tbl.Name] = id + 1
	}
}

// insertRow validates and stores one row and its index entries. fixedRowID,
// if non-nil, is the rowid to use for a table without an INTEGER PRIMARY KEY
// (UPDATE keeps rowids stable).
func (s *Session) insertRow(t *txn, tbl *catalog.Table, row types.Row, fixedRowID *int64) error {
	if err := prepareRow(tbl, row); err != nil {
		return err
	}
	var rowid int64
	switch {
	case tbl.RowIDCol >= 0 && !row[tbl.RowIDCol].IsNull():
		rowid = row[tbl.RowIDCol].I
		s.noteRowID(t, tbl, rowid)
	case fixedRowID != nil:
		rowid = *fixedRowID
	default:
		id, err := s.allocRowID(t, tbl)
		if err != nil {
			return err
		}
		rowid = id
		if tbl.RowIDCol >= 0 {
			row[tbl.RowIDCol] = types.Int(id)
		}
	}
	indexes := t.cat.TableIndexes(tbl.Name)
	for _, ix := range indexes {
		if err := checkUnique(t, tbl, ix, row, rowid); err != nil {
			return err
		}
	}
	err := btree.Open(t.st, tbl.Root).Insert(types.RowIDKey(rowid), types.EncodeRow(nil, row))
	switch {
	case errors.Is(err, btree.ErrExists):
		col := "rowid"
		if tbl.RowIDCol >= 0 {
			col = tbl.Columns[tbl.RowIDCol].Name
		}
		return &ConstraintError{fmt.Sprintf("PRIMARY KEY constraint failed: %s.%s = %d", tbl.Name, col, rowid)}
	case errors.Is(err, btree.ErrTooLarge):
		return fmt.Errorf("row too large: encoded rows are limited to about %d bytes", btree.MaxCellSize-8)
	case err != nil:
		return err
	}
	for _, ix := range indexes {
		if err := btree.Open(t.st, ix.Root).Insert(exec.IndexKey(ix, row, rowid), nil); err != nil {
			if errors.Is(err, btree.ErrTooLarge) {
				return fmt.Errorf("index %s: key too large (max %d bytes)", ix.Name, btree.MaxKeySize)
			}
			return err
		}
	}
	t.stmtDelta[tbl.Name]++
	return nil
}

func checkUnique(t *txn, tbl *catalog.Table, ix *catalog.Index, row types.Row, rowid int64) error {
	if !ix.Unique {
		return nil
	}
	vals := make([]types.Value, len(ix.Columns))
	for i, c := range ix.Columns {
		if row[c].IsNull() {
			return nil // NULLs never conflict
		}
		vals[i] = row[c]
	}
	prefix := exec.IndexPrefix(vals)
	c := btree.Open(t.st, ix.Root).Seek(prefix)
	if c.Valid() && bytes.HasPrefix(c.Key(), prefix) {
		other, err := types.DecodeRowIDKey(c.Key()[len(c.Key())-8:])
		if err == nil && other != rowid {
			kind := "UNIQUE"
			if ix.Implicit && len(tbl.PrimaryKey) > 0 && sameCols(ix.Columns, tbl.PrimaryKey) {
				kind = "PRIMARY KEY"
			}
			names := ""
			for i, col := range ix.Columns {
				if i > 0 {
					names += ", "
				}
				names += tbl.Name + "." + tbl.Columns[col].Name
			}
			return &ConstraintError{fmt.Sprintf("%s constraint failed: %s", kind, names)}
		}
	}
	return c.Err()
}

func sameCols(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// deleteRow removes a row (whose rowid is its last value) and its index
// entries.
func (s *Session) deleteRow(t *txn, tbl *catalog.Table, row types.Row) error {
	rowid := row[len(row)-1].I
	for _, ix := range t.cat.TableIndexes(tbl.Name) {
		if _, err := btree.Open(t.st, ix.Root).Delete(exec.IndexKey(ix, row, rowid)); err != nil {
			return err
		}
	}
	found, err := btree.Open(t.st, tbl.Root).Delete(types.RowIDKey(rowid))
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("internal: row %d of %s vanished", rowid, tbl.Name)
	}
	t.stmtDelta[tbl.Name]--
	return nil
}

// targetRows materializes the rows an UPDATE or DELETE affects before
// changing anything (avoids the Halloween problem).
func (s *Session) targetRows(ctx context.Context, t *txn, table string, where sql.Expr) (*plan.Target, []types.Row, error) {
	ectx := s.execCtx(ctx, t)
	tg, err := s.planner(t, ectx).PlanTarget(table, where)
	if err != nil {
		return nil, nil, err
	}
	it, err := exec.Build(ectx, tg.Node)
	if err != nil {
		return nil, nil, err
	}
	rows, err := exec.Run(it)
	return tg, rows, err
}

func (s *Session) runDelete(ctx context.Context, t *txn, st *sql.Delete) (*Result, error) {
	tbl, err := t.cat.Table(st.Table)
	if err != nil {
		return nil, err
	}
	_, rows, err := s.targetRows(ctx, t, st.Table, st.Where)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if err := s.deleteRow(t, tbl, r); err != nil {
			return nil, err
		}
	}
	n := int64(len(rows))
	return &Result{RowsAffected: n, Tag: fmt.Sprintf("DELETE %d", n)}, nil
}

func (s *Session) runUpdate(ctx context.Context, t *txn, st *sql.Update) (*Result, error) {
	tbl, err := t.cat.Table(st.Table)
	if err != nil {
		return nil, err
	}
	tg, rows, err := s.targetRows(ctx, t, st.Table, st.Where)
	if err != nil {
		return nil, err
	}
	layout := tg.Layout()
	type set struct {
		col int
		ev  plan.Evaluator
	}
	var sets []set
	seen := map[int]bool{}
	for _, a := range st.Set {
		col := tbl.ColumnIndex(a.Column)
		if col < 0 {
			return nil, fmt.Errorf("column %q of table %s does not exist", a.Column, tbl.Name)
		}
		if seen[col] {
			return nil, fmt.Errorf("column %q assigned more than once", a.Column)
		}
		seen[col] = true
		e, err := tg.Bind(a.Value)
		if err != nil {
			return nil, err
		}
		ev, err := plan.Compile(e, layout)
		if err != nil {
			return nil, err
		}
		sets = append(sets, set{col, ev})
	}
	// Compute every new row before writing any, so subqueries in SET see the
	// table as it was when the statement started.
	newRows := make([]types.Row, len(rows))
	for i, old := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		nw := make(types.Row, len(tbl.Columns))
		copy(nw, old[:len(tbl.Columns)])
		for _, a := range sets {
			if nw[a.col], err = a.ev(old); err != nil {
				return nil, err
			}
		}
		if tbl.RowIDCol >= 0 && nw[tbl.RowIDCol].IsNull() {
			return nil, &ConstraintError{fmt.Sprintf("NOT NULL constraint failed: %s.%s", tbl.Name, tbl.Columns[tbl.RowIDCol].Name)}
		}
		newRows[i] = nw
	}
	for i, old := range rows {
		nw := newRows[i]
		if err := s.deleteRow(t, tbl, old); err != nil {
			return nil, err
		}
		rowid := old[len(old)-1].I
		if err := s.insertRow(t, tbl, nw, &rowid); err != nil {
			return nil, err
		}
	}
	n := int64(len(rows))
	return &Result{RowsAffected: n, Tag: fmt.Sprintf("UPDATE %d", n)}, nil
}
