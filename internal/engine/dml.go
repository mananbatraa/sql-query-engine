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

// insertPlan is a planned INSERT.
type insertPlan struct {
	table     *catalog.Table
	positions []int         // table column of each source column
	defaults  types.Row     // for every table column
	query     *plan.Query   // INSERT ... SELECT, or nil
	values    [][]plan.Expr // INSERT ... VALUES
}

func planInsert(p *plan.Planner, st *sql.Insert) (*insertPlan, error) {
	tbl, err := p.Cat.Table(st.Table)
	if err != nil {
		return nil, err
	}
	ip := &insertPlan{table: tbl, positions: make([]int, 0, len(tbl.Columns))}
	if len(st.Columns) == 0 {
		for i := range tbl.Columns {
			ip.positions = append(ip.positions, i)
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
			ip.positions = append(ip.positions, i)
		}
	}
	if st.Select != nil {
		if ip.query, err = p.PlanSelect(st.Select); err != nil {
			return nil, err
		}
		if len(ip.query.Names) != len(ip.positions) {
			return nil, fmt.Errorf("INSERT has %d target columns but SELECT returns %d", len(ip.positions), len(ip.query.Names))
		}
	}
	for _, exprs := range st.Rows {
		if len(exprs) != len(ip.positions) {
			return nil, fmt.Errorf("INSERT has %d target columns but %d values", len(ip.positions), len(exprs))
		}
		row := make([]plan.Expr, len(exprs))
		for i, e := range exprs {
			if row[i], err = p.BindConst(e); err != nil {
				return nil, err
			}
		}
		ip.values = append(ip.values, row)
	}
	ip.defaults, err = defaults(p, tbl)
	return ip, err
}

// source computes the rows to insert.
func (ip *insertPlan) source(ectx *exec.Ctx) ([]types.Row, error) {
	if ip.query != nil {
		it, err := exec.Build(ectx, ip.query.Root)
		if err != nil {
			return nil, err
		}
		return exec.Run(it)
	}
	rows := make([]types.Row, len(ip.values))
	for r, exprs := range ip.values {
		rows[r] = make(types.Row, len(exprs))
		for i, e := range exprs {
			var err error
			if rows[r][i], err = plan.EvalConstant(e); err != nil {
				return nil, err
			}
		}
	}
	return rows, nil
}

func (s *Session) runInsert(ctx context.Context, t *txn, st *sql.Insert, ps *Stmt) (*Result, error) {
	sp, err := s.planFor(t, st, ps)
	if err != nil {
		return nil, err
	}
	ip := sp.insert
	ectx := s.execCtx(ctx, t)
	defer exec.AttachSubqueries(ectx, sp.subplans)()
	source, err := ip.source(ectx)
	if err != nil {
		return nil, err
	}
	n := int64(len(source))
	res := &Result{RowsAffected: n, Tag: fmt.Sprintf("INSERT %d", n)}
	for _, src := range source {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		row := ip.defaults.Clone()
		for i, pos := range ip.positions {
			row[pos] = src[i]
		}
		if res.LastInsertID, err = s.insertRow(t, ip.table, row, nil); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func defaults(p *plan.Planner, tbl *catalog.Table) (types.Row, error) {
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
// (UPDATE keeps rowids stable). It returns the row's rowid.
func (s *Session) insertRow(t *txn, tbl *catalog.Table, row types.Row, fixedRowID *int64) (int64, error) {
	if err := prepareRow(tbl, row); err != nil {
		return 0, err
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
			return 0, err
		}
		rowid = id
		if tbl.RowIDCol >= 0 {
			row[tbl.RowIDCol] = types.Int(id)
		}
	}
	indexes := t.cat.TableIndexes(tbl.Name)
	for _, ix := range indexes {
		if err := checkUnique(t, tbl, ix, row, rowid); err != nil {
			return 0, err
		}
	}
	err := btree.Open(t.st, tbl.Root).Insert(types.RowIDKey(rowid), types.EncodeRow(nil, row))
	switch {
	case errors.Is(err, btree.ErrExists):
		col := "rowid"
		if tbl.RowIDCol >= 0 {
			col = tbl.Columns[tbl.RowIDCol].Name
		}
		return 0, &ConstraintError{fmt.Sprintf("PRIMARY KEY constraint failed: %s.%s = %d", tbl.Name, col, rowid)}
	case errors.Is(err, btree.ErrTooLarge):
		return 0, fmt.Errorf("row too large: encoded rows are limited to about %d bytes", btree.MaxCellSize-8)
	case err != nil:
		return 0, err
	}
	for _, ix := range indexes {
		if err := btree.Open(t.st, ix.Root).Insert(exec.IndexKey(ix, row, rowid), nil); err != nil {
			if errors.Is(err, btree.ErrTooLarge) {
				return 0, fmt.Errorf("index %s: key too large (max %d bytes)", ix.Name, btree.MaxKeySize)
			}
			return 0, err
		}
	}
	t.stmtDelta[tbl.Name]++
	return rowid, nil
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

// updatePlan is a planned UPDATE.
type updatePlan struct {
	target *plan.Target
	sets   []assignment
}

type assignment struct {
	col   int
	value plan.Expr // over the target's layout
}

func planUpdate(p *plan.Planner, st *sql.Update) (*updatePlan, error) {
	tg, err := p.PlanTarget(st.Table, st.Where)
	if err != nil {
		return nil, err
	}
	up, tbl := &updatePlan{target: tg}, tg.Access.Table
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
		up.sets = append(up.sets, assignment{col, e})
	}
	return up, nil
}

// deletePlan is a planned DELETE.
type deletePlan struct{ target *plan.Target }

func planDelete(p *plan.Planner, st *sql.Delete) (*deletePlan, error) {
	tg, err := p.PlanTarget(st.Table, st.Where)
	if err != nil {
		return nil, err
	}
	return &deletePlan{tg}, nil
}

// targetRows materializes the rows an UPDATE or DELETE affects before
// changing anything (avoids the Halloween problem).
func targetRows(ectx *exec.Ctx, tg *plan.Target) ([]types.Row, error) {
	it, err := exec.Build(ectx, tg.Node)
	if err != nil {
		return nil, err
	}
	return exec.Run(it)
}

func (s *Session) runDelete(ctx context.Context, t *txn, st *sql.Delete, ps *Stmt) (*Result, error) {
	sp, err := s.planFor(t, st, ps)
	if err != nil {
		return nil, err
	}
	ectx := s.execCtx(ctx, t)
	defer exec.AttachSubqueries(ectx, sp.subplans)()
	rows, err := targetRows(ectx, sp.del.target)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if err := s.deleteRow(t, sp.del.target.Access.Table, r); err != nil {
			return nil, err
		}
	}
	n := int64(len(rows))
	return &Result{RowsAffected: n, Tag: fmt.Sprintf("DELETE %d", n)}, nil
}

func (s *Session) runUpdate(ctx context.Context, t *txn, st *sql.Update, ps *Stmt) (*Result, error) {
	sp, err := s.planFor(t, st, ps)
	if err != nil {
		return nil, err
	}
	tg := sp.update.target
	tbl := tg.Access.Table
	ectx := s.execCtx(ctx, t)
	defer exec.AttachSubqueries(ectx, sp.subplans)()
	rows, err := targetRows(ectx, tg)
	if err != nil {
		return nil, err
	}
	layout := tg.Layout()
	sets := make([]plan.Evaluator, len(sp.update.sets))
	for i, a := range sp.update.sets {
		if sets[i], err = plan.Compile(a.value, layout); err != nil {
			return nil, err
		}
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
		for j, a := range sp.update.sets {
			if nw[a.col], err = sets[j](old); err != nil {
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
		if _, err := s.insertRow(t, tbl, nw, &rowid); err != nil {
			return nil, err
		}
	}
	n := int64(len(rows))
	return &Result{RowsAffected: n, Tag: fmt.Sprintf("UPDATE %d", n)}, nil
}
