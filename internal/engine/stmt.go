package engine

import (
	"container/list"
	"context"
	"errors"
	"fmt"

	"github.com/mananbatraa/sql-query-engine/internal/catalog"
	"github.com/mananbatraa/sql-query-engine/internal/plan"
	"github.com/mananbatraa/sql-query-engine/internal/sql"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// ErrReadOnly is returned by a write inside a read-only transaction.
var ErrReadOnly = errors.New("cannot write in a read-only transaction")

// stmtCacheSize is how many statements with parameters a session keeps
// prepared (see Session.QueryArgs).
const stmtCacheSize = 128

// Stmt is a prepared statement: parsed once, and planned once for as long as
// the plan stays good. Like the session it belongs to, it is not safe for
// concurrent use.
//
// The plan is generic: parameters are read when it runs, not folded into it.
// Unlike in systems with histograms this costs nothing in plan quality,
// because the cost model never looks at the value a column is compared with.
type Stmt struct {
	s       *Session
	st      sql.Statement
	nparams int
	params  plan.ParamSet
	cached  *stmtPlan
}

// Prepare parses a single statement with optional ? or $n parameters. Names
// are resolved when it first runs.
func (s *Session) Prepare(query string) (*Stmt, error) {
	st, n, err := sql.ParsePrepared(query)
	if err != nil {
		return nil, err
	}
	return &Stmt{s: s, st: st, nparams: n}, nil
}

// NumParams returns how many values Exec needs.
func (st *Stmt) NumParams() int { return st.nparams }

// Exec runs the statement with one value per parameter.
func (st *Stmt) Exec(ctx context.Context, args ...types.Value) (*Result, error) {
	if len(args) != st.nparams {
		return nil, fmt.Errorf("statement takes %d parameters, got %d", st.nparams, len(args))
	}
	st.params.Values = args
	defer func() { st.params.Values = nil }()
	return st.s.execStatement(ctx, st.st, st)
}

// QueryArgs runs one statement with parameters. The session keeps the most
// recently used ones prepared, so repeating the same text skips parsing and
// planning. Statements without parameters are not cached: their text usually
// has the values written into it and would only push useful entries out.
func (s *Session) QueryArgs(ctx context.Context, query string, args ...types.Value) (*Result, error) {
	st, ok := s.stmts.get(query)
	if !ok {
		var err error
		if st, err = s.Prepare(query); err != nil {
			return nil, err
		}
		if st.nparams > 0 {
			s.stmts.put(query, st)
		}
	}
	return st.Exec(ctx, args...)
}

// stmtCache is an LRU map from statement text to prepared statement.
type stmtCache struct {
	byText map[string]*list.Element
	lru    list.List // of *cachedStmt, most recently used first
}

type cachedStmt struct {
	text string
	st   *Stmt
}

func (c *stmtCache) get(text string) (*Stmt, bool) {
	el, ok := c.byText[text]
	if !ok {
		return nil, false
	}
	c.lru.MoveToFront(el)
	return el.Value.(*cachedStmt).st, true
}

func (c *stmtCache) put(text string, st *Stmt) {
	if c.byText == nil {
		c.byText = map[string]*list.Element{}
	}
	c.byText[text] = c.lru.PushFront(&cachedStmt{text, st})
	if c.lru.Len() > stmtCacheSize {
		last := c.lru.Back()
		delete(c.byText, c.lru.Remove(last).(*cachedStmt).text)
	}
}

// ---------------------------------------------------------------------------
// Plans
// ---------------------------------------------------------------------------

// stmtPlan is a planned SELECT, INSERT, UPDATE or DELETE. It holds no
// execution state, so a prepared statement can run it repeatedly.
type stmtPlan struct {
	version  uint64           // catalog version it was built from
	rows     map[string]int64 // row counts the planner saw, by table
	subplans []*plan.SubPlan

	// One of these is set.
	query  *plan.Query
	insert *insertPlan
	update *updatePlan
	del    *deletePlan
}

// planFor returns the plan for st, reusing the prepared statement's (ps may
// be nil) when it is still good. The statement's locks must be held.
func (s *Session) planFor(t *txn, st sql.Statement, ps *Stmt) (*stmtPlan, error) {
	if ps != nil && ps.cached != nil && s.usable(t, ps.cached) {
		s.db.planReuses.Add(1)
		return ps.cached, nil
	}
	counts := &rowCounter{s: s, t: t}
	p := plan.New(t.cat, counts)
	if ps != nil {
		p.Params = &ps.params
		counts.seen = map[string]int64{}
	}
	sp := &stmtPlan{version: t.cat.Version()}
	var err error
	switch st := st.(type) {
	case *sql.Select:
		sp.query, err = p.PlanSelect(st)
	case *sql.Insert:
		sp.insert, err = planInsert(p, st)
	case *sql.Update:
		sp.update, err = planUpdate(p, st)
	case *sql.Delete:
		sp.del, err = planDelete(p, st)
	default:
		err = fmt.Errorf("internal: no plan for %T", st)
	}
	if err != nil {
		return nil, err
	}
	s.db.plansBuilt.Add(1)
	sp.subplans, sp.rows = p.Subplans, counts.seen
	if ps != nil {
		ps.cached = sp
	}
	return sp, nil
}

// usable reports whether a plan built earlier still fits. The catalog must
// be the same: any DDL or ANALYZE, by any session, changes its version. And
// the tables must be about as large as when it was planned, or a statement
// prepared against an empty table would scan it sequentially forever.
func (s *Session) usable(t *txn, sp *stmtPlan) bool {
	if sp.version != t.cat.Version() {
		return false
	}
	for name, then := range sp.rows {
		now, ok := s.cachedRowCount(t, name)
		if !ok || resized(then, now) {
			return false
		}
	}
	return true
}

// resized reports whether a table more than doubled or halved, ignoring
// changes too small to matter.
func resized(then, now int64) bool {
	const slack = 64
	return now > 2*then+slack || then > 2*now+slack
}

// PlanStats counts plans built and plans reused by prepared statements.
type PlanStats struct{ Built, Reused uint64 }

// PlanStats returns the counters since the database was opened.
func (db *DB) PlanStats() PlanStats {
	return PlanStats{Built: db.plansBuilt.Load(), Reused: db.planReuses.Load()}
}

var _ plan.StatsSource = (*rowCounter)(nil)

// rowCounter feeds live row counts to the planner: the committed count (from
// a lazy full count the first time a table is planned) plus this
// transaction's own uncommitted changes.
type rowCounter struct {
	s *Session
	t *txn
	// seen, if non-nil, records every count given out.
	seen map[string]int64
}

func (r *rowCounter) RowCount(tbl *catalog.Table) (int64, error) {
	n, ok := r.s.cachedRowCount(r.t, tbl.Name)
	if !ok {
		var err error
		if n, err = r.s.countRows(r.t, tbl); err != nil {
			return 0, err
		}
	}
	if r.seen != nil {
		r.seen[tbl.Name] = n
	}
	return n, nil
}
