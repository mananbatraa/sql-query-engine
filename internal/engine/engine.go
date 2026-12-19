// Package engine ties the layers together: it opens a database, runs SQL in
// sessions, manages transactions (strict two-phase locking over tables plus
// page-level WAL transactions) and implements DDL and DML.
package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mananbatraa/sql-query-engine/internal/btree"
	"github.com/mananbatraa/sql-query-engine/internal/catalog"
	"github.com/mananbatraa/sql-query-engine/internal/exec"
	"github.com/mananbatraa/sql-query-engine/internal/lock"
	"github.com/mananbatraa/sql-query-engine/internal/plan"
	"github.com/mananbatraa/sql-query-engine/internal/sql"
	"github.com/mananbatraa/sql-query-engine/internal/storage"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// Options configures a database.
type Options struct {
	// PoolPages is the buffer pool size in 4 KiB pages (default 1024).
	PoolPages int
	// CheckpointBytes is the WAL size that triggers a checkpoint (default
	// 8 MiB; negative disables automatic checkpoints).
	CheckpointBytes int64
	// LockTimeout bounds how long a statement waits for a table lock
	// (default 10s).
	LockTimeout time.Duration
}

// DB is an open database. It is safe for concurrent use by many sessions.
type DB struct {
	opts  Options
	store *storage.Store
	locks *lock.Manager

	mu        sync.Mutex
	cat       *catalog.Catalog
	rowCounts map[string]int64 // committed row counts, filled lazily
}

// Open opens or creates a database file. The WAL lives next to it with a
// "-wal" suffix. The path ":memory:" opens a private in-memory database.
func Open(path string, opts Options) (*DB, error) {
	if path == ":memory:" || path == "" {
		return OpenFiles(storage.NewMemFile(), storage.NewMemFile(), opts)
	}
	data, err := storage.OpenOSFile(path)
	if err != nil {
		return nil, err
	}
	wal, err := storage.OpenOSFile(path + "-wal")
	if err != nil {
		_ = data.Close()
		return nil, err
	}
	db, err := OpenFiles(data, wal, opts)
	if err != nil {
		_ = data.Close()
		_ = wal.Close()
	}
	return db, err
}

// OpenFiles opens a database over arbitrary files (tests use MemFiles to
// simulate crashes).
func OpenFiles(data, wal storage.File, opts Options) (*DB, error) {
	if opts.LockTimeout <= 0 {
		opts.LockTimeout = 10 * time.Second
	}
	st, isNew, err := storage.Open(data, wal, storage.Options{PoolPages: opts.PoolPages, CheckpointBytes: opts.CheckpointBytes})
	if err != nil {
		return nil, err
	}
	db := &DB{opts: opts, store: st, locks: lock.New(), rowCounts: map[string]int64{}}
	if isNew {
		tx := st.Begin()
		if err := catalog.Bootstrap(tx); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	tx := st.Begin()
	cat, err := catalog.Load(tx)
	_ = tx.Rollback()
	if err != nil {
		return nil, err
	}
	db.cat = cat
	return db, nil
}

// Close checkpoints and closes the database. Sessions must be closed first.
func (db *DB) Close() error { return db.store.Close() }

// Store exposes the storage layer (stats, recovery info, crash tests).
func (db *DB) Store() *storage.Store { return db.store }

func (db *DB) catalog() *catalog.Catalog {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.cat
}

func (db *DB) setCatalog(c *catalog.Catalog) {
	db.mu.Lock()
	db.cat = c
	db.mu.Unlock()
}

// Exec runs a script in a fresh autocommit session.
func (db *DB) Exec(ctx context.Context, script string) ([]*Result, error) {
	s := db.NewSession()
	defer s.Close()
	return s.Exec(ctx, script)
}

// Result is the outcome of one statement.
type Result struct {
	Columns      []string
	Rows         []types.Row
	RowsAffected int64
	// Tag summarizes the statement, e.g. "INSERT 3" or "CREATE TABLE".
	Tag string
}

// Session is a connection: a sequence of statements with at most one open
// explicit transaction. A session is not safe for concurrent use.
type Session struct {
	db *DB
	tx *txn
}

type txn struct {
	st       *storage.Tx
	explicit bool
	// ddl marks transactions that changed the catalog; on rollback the
	// in-memory catalog is reloaded.
	ddl        bool
	ddlTables  map[string]bool
	delta      map[string]int64 // row count changes, applied at commit
	stmtDelta  map[string]int64
	nextRowID  map[string]int64
	stmtIsDDL  bool
	cat        *catalog.Catalog
	lockHolder uint64
}

// NewSession opens a session.
func (db *DB) NewSession() *Session { return &Session{db: db} }

// InTransaction reports whether an explicit transaction is open.
func (s *Session) InTransaction() bool { return s.tx != nil }

// Close rolls back any open transaction.
func (s *Session) Close() {
	if s.tx != nil {
		_ = s.finish(s.tx, false)
		s.tx = nil
	}
}

// Exec parses and runs a script, returning one result per statement. It
// stops at the first error.
func (s *Session) Exec(ctx context.Context, script string) ([]*Result, error) {
	stmts, err := sql.ParseAll(script)
	if err != nil {
		return nil, err
	}
	var out []*Result
	for _, st := range stmts {
		r, err := s.ExecStatement(ctx, st)
		if err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Query runs one statement and returns its result.
func (s *Session) Query(ctx context.Context, query string) (*Result, error) {
	st, err := sql.Parse(query)
	if err != nil {
		return nil, err
	}
	return s.ExecStatement(ctx, st)
}

func (s *Session) begin(explicit bool) *txn {
	stx := s.db.store.Begin()
	return &txn{
		st: stx, explicit: explicit, lockHolder: stx.ID(),
		delta: map[string]int64{}, nextRowID: map[string]int64{}, ddlTables: map[string]bool{},
		cat: s.db.catalog(),
	}
}

// finish commits or rolls back t and releases its locks.
func (s *Session) finish(t *txn, commit bool) error {
	db := s.db
	var err error
	if commit {
		err = t.st.Commit()
		if err != nil {
			commit = false
		}
	} else {
		_ = t.st.Rollback()
	}
	db.mu.Lock()
	if commit {
		for name, d := range t.delta {
			if n, ok := db.rowCounts[name]; ok {
				db.rowCounts[name] = n + d
			}
		}
	}
	for name := range t.ddlTables {
		delete(db.rowCounts, name)
	}
	db.mu.Unlock()
	if t.ddl && !commit {
		// Reload the catalog from the restored pages.
		rtx := db.store.Begin()
		if cat, lerr := catalog.Load(rtx); lerr == nil {
			db.setCatalog(cat)
		} else if err == nil {
			err = lerr
		}
		_ = rtx.Rollback()
	}
	db.locks.ReleaseAll(t.lockHolder)
	return err
}

// ExecStatement runs one parsed statement.
func (s *Session) ExecStatement(ctx context.Context, st sql.Statement) (*Result, error) {
	switch st.(type) {
	case *sql.Begin:
		if s.tx != nil {
			return nil, errors.New("a transaction is already in progress")
		}
		s.tx = s.begin(true)
		return &Result{Tag: "BEGIN"}, nil
	case *sql.Commit:
		if s.tx == nil {
			return nil, errors.New("no transaction is in progress")
		}
		t := s.tx
		s.tx = nil
		if err := s.finish(t, true); err != nil {
			return nil, fmt.Errorf("commit failed, transaction rolled back: %w", err)
		}
		return &Result{Tag: "COMMIT"}, nil
	case *sql.Rollback:
		if s.tx == nil {
			return nil, errors.New("no transaction is in progress")
		}
		t := s.tx
		s.tx = nil
		_ = s.finish(t, false)
		return &Result{Tag: "ROLLBACK"}, nil
	}

	t := s.tx
	auto := t == nil
	if auto {
		t = s.begin(false)
	}
	t.cat = s.db.catalog()
	if !auto {
		// Statement savepoint: only needed inside explicit transactions;
		// an autocommit statement rolls back the whole transaction.
		t.st.BeginStatement()
	}
	t.stmtDelta = map[string]int64{}
	t.stmtIsDDL = false
	res, err := s.run(ctx, t, st)
	if err != nil {
		if auto {
			_ = s.finish(t, false)
			return nil, err
		}
		if errors.Is(err, lock.ErrDeadlock) {
			s.tx = nil
			_ = s.finish(t, false)
			return nil, fmt.Errorf("%w; transaction rolled back", err)
		}
		// Statement-level atomicity: undo this statement only.
		t.st.RollbackStatement()
		if t.stmtIsDDL {
			if cat, lerr := catalog.Load(t.st); lerr == nil {
				s.db.setCatalog(cat)
			}
		}
		return nil, err
	}
	t.st.EndStatement()
	for k, v := range t.stmtDelta {
		t.delta[k] += v
	}
	if auto {
		if err := s.finish(t, true); err != nil {
			return nil, fmt.Errorf("commit failed: %w", err)
		}
	}
	return res, nil
}

// ---------------------------------------------------------------------------
// Locking
// ---------------------------------------------------------------------------

const catalogLock = "catalog"

func tableLock(name string) string { return "table:" + name }

func (s *Session) acquire(ctx context.Context, t *txn, name string, mode lock.Mode) error {
	ctx, cancel := context.WithTimeout(ctx, s.db.opts.LockTimeout)
	defer cancel()
	return s.db.locks.Acquire(ctx, t.lockHolder, name, mode)
}

// lockFor takes the catalog lock and the table locks a statement needs.
// Tables are locked in name order to make deadlocks less likely.
func (s *Session) lockFor(ctx context.Context, t *txn, catMode lock.Mode, read, write []string) error {
	if err := s.acquire(ctx, t, catalogLock, catMode); err != nil {
		return err
	}
	// The catalog may have changed while waiting for the lock.
	t.cat = s.db.catalog()
	modes := map[string]lock.Mode{}
	for _, r := range read {
		modes[r] = max(modes[r], lock.Shared)
	}
	for _, w := range write {
		modes[w] = lock.Exclusive
	}
	for _, name := range slices.Sorted(maps.Keys(modes)) {
		if err := s.acquire(ctx, t, tableLock(name), modes[name]); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Statement dispatch
// ---------------------------------------------------------------------------

// planner returns a planner for one statement. Subqueries it plans run in
// ectx.
func (s *Session) planner(t *txn, ectx *exec.Ctx) *plan.Planner {
	p := plan.New(t.cat, &rowCounter{s: s, t: t})
	p.OnSubplan = func(sp *plan.SubPlan) { exec.AttachSubquery(ectx, sp) }
	return p
}

func (s *Session) execCtx(ctx context.Context, t *txn) *exec.Ctx {
	return &exec.Ctx{Tx: t.st, Interrupt: interrupt(ctx)}
}

// explainWithSubplans renders a plan followed by its SubPlans.
func explainWithSubplans(root plan.Node, subs []*plan.SubPlan, annotate func(plan.Node) string) string {
	text := plan.Explain(root, annotate)
	for _, sp := range subs {
		text += "\n" + sp.Header() + "\n" + indent(plan.Explain(sp.Root, annotate))
	}
	return text
}

func (s *Session) run(ctx context.Context, t *txn, st sql.Statement) (*Result, error) {
	switch st := st.(type) {
	case *sql.Select:
		if err := s.lockFor(ctx, t, lock.Shared, sql.TablesRead(st), nil); err != nil {
			return nil, err
		}
		return s.runSelect(ctx, t, st)
	case *sql.Insert:
		if err := s.lockFor(ctx, t, lock.Shared, sql.TablesRead(st), []string{st.Table}); err != nil {
			return nil, err
		}
		return s.runInsert(ctx, t, st)
	case *sql.Update:
		if err := s.lockFor(ctx, t, lock.Shared, sql.TablesRead(st), []string{st.Table}); err != nil {
			return nil, err
		}
		return s.runUpdate(ctx, t, st)
	case *sql.Delete:
		if err := s.lockFor(ctx, t, lock.Shared, sql.TablesRead(st), []string{st.Table}); err != nil {
			return nil, err
		}
		return s.runDelete(ctx, t, st)
	case *sql.CreateTable, *sql.DropTable, *sql.AlterTable, *sql.CreateIndex, *sql.DropIndex, *sql.Analyze:
		// DDL takes the catalog exclusively, which excludes every other
		// statement (they all hold the catalog shared).
		if err := s.lockFor(ctx, t, lock.Exclusive, nil, nil); err != nil {
			return nil, err
		}
		t.stmtIsDDL = true
		t.ddl = true
		return s.runDDL(ctx, t, st)
	case *sql.Explain:
		return s.runExplain(ctx, t, st)
	}
	return nil, fmt.Errorf("unsupported statement %T", st)
}

func interrupt(ctx context.Context) func() error {
	return ctx.Err
}

func (s *Session) runSelect(ctx context.Context, t *txn, st *sql.Select) (*Result, error) {
	ectx := s.execCtx(ctx, t)
	q, err := s.planner(t, ectx).PlanSelect(st)
	if err != nil {
		return nil, err
	}
	it, err := exec.Build(ectx, q.Root)
	if err != nil {
		return nil, err
	}
	rows, err := exec.Run(it)
	if err != nil {
		return nil, err
	}
	return &Result{Columns: q.Names, Rows: rows, Tag: fmt.Sprintf("SELECT %d", len(rows))}, nil
}

func (s *Session) runExplain(ctx context.Context, t *txn, st *sql.Explain) (*Result, error) {
	var text string
	switch inner := st.Stmt.(type) {
	case *sql.Select:
		if err := s.lockFor(ctx, t, lock.Shared, sql.TablesRead(inner), nil); err != nil {
			return nil, err
		}
		ectx := s.execCtx(ctx, t)
		ectx.Analyze = st.Analyze
		p := s.planner(t, ectx)
		q, err := p.PlanSelect(inner)
		if err != nil {
			return nil, err
		}
		if !st.Analyze {
			text = explainWithSubplans(q.Root, p.Subplans, nil)
			break
		}
		it, err := exec.Build(ectx, q.Root)
		if err != nil {
			return nil, err
		}
		start := time.Now()
		rows, err := exec.Run(it)
		if err != nil {
			return nil, err
		}
		elapsed := time.Since(start)
		text = explainWithSubplans(q.Root, p.Subplans, func(n plan.Node) string {
			ns := ectx.Stats[n]
			if ns == nil {
				return "(never executed)"
			}
			return fmt.Sprintf("(actual rows=%d loops=%d time=%s)", ns.Rows, ns.Loops, fmtDuration(ns.Time))
		})
		text += fmt.Sprintf("\nExecution: %d rows in %s", len(rows), fmtDuration(elapsed))
	case *sql.Update, *sql.Delete:
		if st.Analyze {
			return nil, errors.New("EXPLAIN ANALYZE supports SELECT only")
		}
		table, where, verb := "", sql.Expr(nil), ""
		if u, ok := inner.(*sql.Update); ok {
			table, where, verb = u.Table, u.Where, "Update"
		} else {
			d := inner.(*sql.Delete)
			table, where, verb = d.Table, d.Where, "Delete"
		}
		if err := s.lockFor(ctx, t, lock.Shared, append(sql.TablesRead(inner), table), nil); err != nil {
			return nil, err
		}
		p := s.planner(t, s.execCtx(ctx, t))
		tg, err := p.PlanTarget(table, where)
		if err != nil {
			return nil, err
		}
		text = verb + " " + table + "\n" + indent(explainWithSubplans(tg.Node, p.Subplans, nil))
	case *sql.Insert:
		if st.Analyze {
			return nil, errors.New("EXPLAIN ANALYZE supports SELECT only")
		}
		text = "Insert into " + inner.Table
		if inner.Select != nil {
			if err := s.lockFor(ctx, t, lock.Shared, sql.TablesRead(inner), nil); err != nil {
				return nil, err
			}
			p := s.planner(t, s.execCtx(ctx, t))
			q, err := p.PlanSelect(inner.Select)
			if err != nil {
				return nil, err
			}
			text += "\n" + indent(explainWithSubplans(q.Root, p.Subplans, nil))
		} else {
			text += fmt.Sprintf(" (%d rows of VALUES)", len(inner.Rows))
		}
	default:
		return nil, fmt.Errorf("EXPLAIN does not support %T", st.Stmt)
	}
	res := &Result{Columns: []string{"plan"}, Tag: "EXPLAIN"}
	for line := range strings.SplitSeq(text, "\n") {
		res.Rows = append(res.Rows, types.Row{types.Text(line)})
	}
	return res, nil
}

func indent(s string) string {
	return "└─ " + strings.ReplaceAll(s, "\n", "\n   ")
}

func fmtDuration(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return fmt.Sprintf("%.1fµs", float64(d.Nanoseconds())/1e3)
	case d < time.Second:
		return fmt.Sprintf("%.2fms", float64(d.Nanoseconds())/1e6)
	}
	return d.Round(time.Millisecond).String()
}

// rowCounter feeds live row counts to the planner: the committed count (from
// a lazy full count the first time a table is planned) plus this
// transaction's own uncommitted changes.
type rowCounter struct {
	s *Session
	t *txn
}

func (r *rowCounter) RowCount(tbl *catalog.Table) (int64, error) {
	db := r.s.db
	own := r.t.delta[tbl.Name] + r.t.stmtDelta[tbl.Name]
	db.mu.Lock()
	n, ok := db.rowCounts[tbl.Name]
	db.mu.Unlock()
	if ok {
		return n + own, nil
	}
	var count int64
	c := btree.Open(r.t.st, tbl.Root).First()
	for ; c.Valid(); c.Next() {
		count++
	}
	if err := c.Err(); err != nil {
		return 0, err
	}
	if !r.t.ddlTables[tbl.Name] {
		db.mu.Lock()
		db.rowCounts[tbl.Name] = count - own
		db.mu.Unlock()
	}
	return count, nil
}
