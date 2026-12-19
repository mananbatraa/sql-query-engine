package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/mananbatraa/sql-query-engine/internal/btree"
	"github.com/mananbatraa/sql-query-engine/internal/catalog"
	"github.com/mananbatraa/sql-query-engine/internal/exec"
	"github.com/mananbatraa/sql-query-engine/internal/plan"
	"github.com/mananbatraa/sql-query-engine/internal/sql"
	"github.com/mananbatraa/sql-query-engine/internal/storage"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

func (s *Session) runDDL(ctx context.Context, t *txn, st sql.Statement) (*Result, error) {
	switch st := st.(type) {
	case *sql.CreateTable:
		return s.createTable(t, st)
	case *sql.DropTable:
		if _, err := t.cat.Table(st.Name); err != nil {
			if st.IfExists && errors.Is(err, catalog.ErrNotFound) {
				return &Result{Tag: "DROP TABLE"}, nil
			}
			return nil, err
		}
		if err := t.cat.DropTable(t.st, st.Name); err != nil {
			return nil, err
		}
		t.ddlTables[st.Name] = true
		delete(t.nextRowID, st.Name)
		return &Result{Tag: "DROP TABLE"}, nil
	case *sql.AlterTable:
		return s.alterTable(ctx, t, st)
	case *sql.CreateIndex:
		return s.createIndex(ctx, t, st)
	case *sql.DropIndex:
		ix, ok := t.cat.Index(st.Name)
		if !ok {
			if st.IfExists {
				return &Result{Tag: "DROP INDEX"}, nil
			}
			return nil, fmt.Errorf("index %s %w", st.Name, catalog.ErrNotFound)
		}
		if ix.Implicit {
			return nil, fmt.Errorf("cannot drop index %s: it enforces a PRIMARY KEY or UNIQUE constraint", ix.Name)
		}
		if err := t.cat.DropIndex(t.st, st.Name); err != nil {
			return nil, err
		}
		return &Result{Tag: "DROP INDEX"}, nil
	case *sql.Analyze:
		return s.analyze(ctx, t, st)
	}
	return nil, fmt.Errorf("unsupported statement %T", st)
}

func (s *Session) createTable(t *txn, st *sql.CreateTable) (*Result, error) {
	if _, err := t.cat.Table(st.Name); err == nil {
		if st.IfNotExists {
			return &Result{Tag: "CREATE TABLE"}, nil
		}
		return nil, fmt.Errorf("table %s %w", st.Name, catalog.ErrExists)
	}
	tbl := &catalog.Table{Name: st.Name, RowIDCol: -1}
	p := plan.New(t.cat, nil)
	var pk []int
	var uniques [][]int
	for i, c := range st.Columns {
		if tbl.ColumnIndex(c.Name) >= 0 {
			return nil, fmt.Errorf("column %q specified more than once", c.Name)
		}
		col := catalog.Column{Name: c.Name, Type: c.Type, NotNull: c.NotNull}
		if c.Default != nil {
			if hasSubquery(c.Default) {
				return nil, fmt.Errorf("DEFAULT for %s cannot contain a subquery", c.Name)
			}
			v, err := p.EvalConst(c.Default)
			if err != nil {
				return nil, fmt.Errorf("DEFAULT for %s must be a constant: %w", c.Name, err)
			}
			if _, err := types.Coerce(v, c.Type); err != nil {
				return nil, fmt.Errorf("DEFAULT for %s: %w", c.Name, err)
			}
			col.Default = c.Default.String()
		}
		tbl.Columns = append(tbl.Columns, col)
		if c.PrimaryKey {
			if pk != nil {
				return nil, errors.New("multiple primary keys are not allowed")
			}
			pk = []int{i}
		}
		if c.Unique {
			uniques = append(uniques, []int{i})
		}
	}
	if st.PrimaryKey != nil {
		if pk != nil {
			return nil, errors.New("multiple primary keys are not allowed")
		}
		for _, name := range st.PrimaryKey {
			i := tbl.ColumnIndex(name)
			if i < 0 {
				return nil, fmt.Errorf("primary key column %q does not exist", name)
			}
			pk = append(pk, i)
		}
	}
	tbl.PrimaryKey = pk
	for _, c := range pk {
		tbl.Columns[c].NotNull = true
	}
	// A single INTEGER primary key becomes the rowid: the table is clustered
	// on it and lookups by it need no secondary index.
	implicitPK := false
	if len(pk) == 1 && tbl.Columns[pk[0]].Type == types.TypeInt {
		tbl.RowIDCol = pk[0]
	} else if len(pk) > 0 {
		implicitPK = true
	}
	if err := t.cat.CreateTable(t.st, tbl); err != nil {
		return nil, err
	}
	t.ddlTables[tbl.Name] = true
	if implicitPK {
		if err := t.cat.CreateIndex(t.st, &catalog.Index{Name: tbl.Name + "_pkey", Table: tbl.Name, Columns: pk, Unique: true, Implicit: true}); err != nil {
			return nil, err
		}
	}
	for _, u := range uniques {
		if len(pk) == 1 && pk[0] == u[0] {
			continue // already enforced by the primary key
		}
		name := fmt.Sprintf("%s_%s_key", tbl.Name, tbl.Columns[u[0]].Name)
		if err := t.cat.CreateIndex(t.st, &catalog.Index{Name: name, Table: tbl.Name, Columns: u, Unique: true, Implicit: true}); err != nil {
			return nil, err
		}
	}
	return &Result{Tag: "CREATE TABLE"}, nil
}

func (s *Session) createIndex(ctx context.Context, t *txn, st *sql.CreateIndex) (*Result, error) {
	if _, ok := t.cat.Index(st.Name); ok {
		if st.IfNotExists {
			return &Result{Tag: "CREATE INDEX"}, nil
		}
		return nil, fmt.Errorf("index %s %w", st.Name, catalog.ErrExists)
	}
	tbl, err := t.cat.Table(st.Table)
	if err != nil {
		return nil, err
	}
	ix := &catalog.Index{Name: st.Name, Table: tbl.Name, Unique: st.Unique}
	seen := map[int]bool{}
	for _, name := range st.Columns {
		i := tbl.ColumnIndex(name)
		if i < 0 {
			return nil, fmt.Errorf("column %q does not exist", name)
		}
		if seen[i] {
			return nil, fmt.Errorf("column %q appears twice in index", name)
		}
		seen[i] = true
		ix.Columns = append(ix.Columns, i)
	}
	if err := t.cat.CreateIndex(t.st, ix); err != nil {
		return nil, err
	}
	if err := backfillIndex(ctx, t, tbl, ix); err != nil {
		return nil, err
	}
	return &Result{Tag: "CREATE INDEX"}, nil
}

// backfillIndex adds every existing row of tbl to the new index ix,
// enforcing uniqueness.
func backfillIndex(ctx context.Context, t *txn, tbl *catalog.Table, ix *catalog.Index) error {
	tree := btree.Open(t.st, ix.Root)
	c := btree.Open(t.st, tbl.Root).First()
	for ; c.Valid(); c.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		row, err := exec.DecodeTableRow(tbl, c.Key(), c.Value())
		if err != nil {
			return err
		}
		rowid := row[len(row)-1].I
		if err := checkUnique(t, tbl, ix, row, rowid); err != nil {
			return err
		}
		if err := tree.Insert(exec.IndexKey(ix, row, rowid), nil); err != nil {
			return err
		}
	}
	return c.Err()
}

func (s *Session) alterTable(ctx context.Context, t *txn, st *sql.AlterTable) (*Result, error) {
	res := &Result{Tag: "ALTER TABLE"}
	tbl, err := t.cat.Table(st.Name)
	if err != nil {
		return nil, err
	}
	switch {
	case st.AddColumn != nil:
		return s.addColumn(ctx, t, tbl, st)
	case st.RenameColumn != "":
		i := tbl.ColumnIndex(st.RenameColumn)
		if i < 0 {
			return nil, fmt.Errorf("column %q does not exist", st.RenameColumn)
		}
		if err := t.cat.RenameColumn(t.st, tbl.Name, i, st.NewName); err != nil {
			return nil, err
		}
		return res, nil
	default:
		if err := t.cat.RenameTable(t.st, tbl.Name, st.NewName); err != nil {
			return nil, err
		}
		t.ddlTables[tbl.Name] = true
		t.ddlTables[st.NewName] = true
		if id, ok := t.nextRowID[tbl.Name]; ok {
			t.nextRowID[st.NewName] = id
			delete(t.nextRowID, tbl.Name)
		}
		return res, nil
	}
}

// addColumn appends a column without rewriting rows: existing rows read the
// column's DEFAULT (or NULL) through the catalog's missing value.
func (s *Session) addColumn(ctx context.Context, t *txn, tbl *catalog.Table, st *sql.AlterTable) (*Result, error) {
	c := st.AddColumn
	if tbl.ColumnIndex(c.Name) >= 0 {
		if st.IfNotExists {
			return &Result{Tag: "ALTER TABLE"}, nil
		}
		return nil, fmt.Errorf("column %s.%s %w", tbl.Name, c.Name, catalog.ErrExists)
	}
	if c.PrimaryKey {
		return nil, errors.New("cannot add a PRIMARY KEY column to an existing table")
	}
	col := catalog.Column{Name: c.Name, Type: c.Type, NotNull: c.NotNull}
	missing := types.Null
	if c.Default != nil {
		if hasSubquery(c.Default) {
			return nil, fmt.Errorf("DEFAULT for %s cannot contain a subquery", c.Name)
		}
		v, err := plan.New(t.cat, nil).EvalConst(c.Default)
		if err != nil {
			return nil, fmt.Errorf("DEFAULT for %s must be a constant: %w", c.Name, err)
		}
		if missing, err = types.Coerce(v, c.Type); err != nil {
			return nil, fmt.Errorf("DEFAULT for %s: %w", c.Name, err)
		}
		col.Default = c.Default.String()
	}
	if c.NotNull && missing.IsNull() {
		cur := btree.Open(t.st, tbl.Root).First()
		if cur.Valid() {
			return nil, &ConstraintError{fmt.Sprintf("NOT NULL constraint failed: %s.%s has existing rows and no non-NULL DEFAULT", tbl.Name, c.Name)}
		}
		if err := cur.Err(); err != nil {
			return nil, err
		}
	}
	if err := t.cat.AddColumn(t.st, tbl.Name, col, missing); err != nil {
		return nil, err
	}
	t.ddlTables[tbl.Name] = true
	if c.Unique {
		ntbl, err := t.cat.Table(tbl.Name)
		if err != nil {
			return nil, err
		}
		ix := &catalog.Index{
			Name: fmt.Sprintf("%s_%s_key", tbl.Name, c.Name), Table: tbl.Name,
			Columns: []int{len(ntbl.Columns) - 1}, Unique: true, Implicit: true,
		}
		if err := t.cat.CreateIndex(t.st, ix); err != nil {
			return nil, err
		}
		if err := backfillIndex(ctx, t, ntbl, ix); err != nil {
			return nil, err
		}
	}
	return &Result{Tag: "ALTER TABLE"}, nil
}

func (s *Session) analyze(ctx context.Context, t *txn, st *sql.Analyze) (*Result, error) {
	tables := t.cat.Tables()
	if st.Table != "" {
		tbl, err := t.cat.Table(st.Table)
		if err != nil {
			return nil, err
		}
		tables = []*catalog.Table{tbl}
	}
	for _, tbl := range tables {
		stats, err := collectStats(ctx, t.st, tbl)
		if err != nil {
			return nil, err
		}
		if err := t.cat.SetStats(t.st, tbl.Name, stats); err != nil {
			return nil, err
		}
		t.ddlTables[tbl.Name] = true // recount lazily after commit
	}
	return &Result{Tag: "ANALYZE"}, nil
}

// collectStats scans a table for row count, page estimate, distinct values
// and NULL counts per column.
func collectStats(ctx context.Context, tx *storage.Tx, tbl *catalog.Table) (*catalog.Stats, error) {
	st := &catalog.Stats{Distinct: make([]int64, len(tbl.Columns)), Nulls: make([]int64, len(tbl.Columns))}
	distinct := make([]map[string]struct{}, len(tbl.Columns))
	for i := range distinct {
		distinct[i] = map[string]struct{}{}
	}
	var bytes int64
	c := btree.Open(tx, tbl.Root).First()
	for ; c.Valid(); c.Next() {
		if st.Rows%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		row, err := exec.DecodeTableRow(tbl, c.Key(), c.Value())
		if err != nil {
			return nil, err
		}
		st.Rows++
		bytes += int64(len(c.Key()) + len(c.Value()) + 4)
		for i := range tbl.Columns {
			if row[i].IsNull() {
				st.Nulls[i]++
				continue
			}
			distinct[i][string(types.EncodeKey(nil, row[i]))] = struct{}{}
		}
	}
	if err := c.Err(); err != nil {
		return nil, err
	}
	for i := range distinct {
		st.Distinct[i] = int64(len(distinct[i]))
	}
	// Leaves are on average ~70% full after random inserts.
	st.Pages = max(1, bytes*10/7/storage.PageSize)
	return st, nil
}

func hasSubquery(e sql.Expr) bool {
	found := false
	sql.WalkExpr(e, func(x sql.Expr) {
		switch x.(type) {
		case *sql.Subquery, *sql.Exists, *sql.InSubquery:
			found = true
		}
	})
	return found
}
