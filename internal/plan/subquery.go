package plan

import (
	"errors"
	"fmt"
	"strings"

	"github.com/mananbatraa/sql-query-engine/internal/sql"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// Subqueries are planned in one of two ways.
//
// Decorrelation: an EXISTS, NOT EXISTS or IN subquery that is a top-level
// WHERE conjunct and has no aggregation or LIMIT is joined into the outer
// query as a semi join (EXISTS, IN) or anti join (NOT EXISTS). Its WHERE
// conditions that mention outer columns become join conditions, so the join
// planner can pick a hash join or an index nested-loop join for it.
//
// Otherwise the subquery becomes a SubPlan: a separately planned query that
// an expression runs. An uncorrelated SubPlan runs once per statement. A
// correlated one reads the outer row's values through OuterRef parameters
// and is re-run for each distinct combination of them (results are
// memoized). Parameters can drive index lookups inside the subplan, so
// "WHERE o.customer_id = c.id" probes an index on orders.customer_id.

// SubqueryKind says what a subquery expression computes.
type SubqueryKind uint8

// Subquery kinds.
const (
	SubScalar SubqueryKind = iota // (SELECT x ...): one value
	SubExists                     // EXISTS (SELECT ...)
	SubIn                         // x [NOT] IN (SELECT y ...)
)

// RowIter is an opened row stream.
type RowIter interface {
	Next() (types.Row, error)
	Close() error
}

// SubqueryRunner opens a SubPlan's root for one execution.
type SubqueryRunner func(root Node) (RowIter, error)

// SubPlan is a separately planned subquery. Params are the cells its
// OuterRefs read; an expression sets them before each run.
type SubPlan struct {
	ID         int
	Root       Node
	Params     []*types.Value
	ParamNames []string
	// Run is attached by the executor before the statement runs.
	Run SubqueryRunner
}

// Correlated reports whether the subplan reads outer values.
func (sp *SubPlan) Correlated() bool { return len(sp.Params) > 0 }

// Header is the EXPLAIN title line for the subplan.
func (sp *SubPlan) Header() string {
	if !sp.Correlated() {
		return fmt.Sprintf("SubPlan %d (runs once)", sp.ID)
	}
	return fmt.Sprintf("SubPlan %d (correlated on %s)", sp.ID, strings.Join(sp.ParamNames, ", "))
}

type (
	// OuterRef reads a value of the enclosing query's current row: a
	// correlated subquery's parameter.
	OuterRef struct {
		Cell *types.Value
		Name string
	}
	// Subquery runs a SubPlan. Corr are the outer-side expressions whose
	// values fill Plan.Params, in order.
	Subquery struct {
		Kind SubqueryKind
		X    Expr // SubIn: the left operand
		Not  bool // SubIn: NOT IN
		Corr []Expr
		Plan *SubPlan
	}
)

func (e *OuterRef) String() string { return "$" + e.Name }

func (e *Subquery) String() string {
	ref := fmt.Sprintf("SubPlan %d", e.Plan.ID)
	switch e.Kind {
	case SubExists:
		return "EXISTS(" + ref + ")"
	case SubIn:
		if e.Not {
			return paren(e.X) + " NOT IN (" + ref + ")"
		}
		return paren(e.X) + " IN (" + ref + ")"
	}
	return "(" + ref + ")"
}

// corrCtx collects the outer values a subquery being bound refers to.
type corrCtx struct {
	outer *scope
	index map[any]int
	corr  []Expr
	cells []*types.Value
	names []string
}

// ref returns the parameter standing for an outer expression (a ColRef or
// an OuterRef of a further-out query) inside the subquery.
func (c *corrCtx) ref(outer Expr, name string) Expr {
	var key any
	switch o := outer.(type) {
	case *ColRef:
		key = o.ID
	case *OuterRef:
		key = o.Cell
	}
	i, ok := c.index[key]
	if !ok {
		if c.index == nil {
			c.index = map[any]int{}
		}
		i = len(c.corr)
		c.index[key] = i
		c.corr = append(c.corr, outer)
		c.cells = append(c.cells, new(types.Value))
		c.names = append(c.names, name)
	}
	return &OuterRef{Cell: c.cells[i], Name: name}
}

// lookup resolves a column reference in sc, then in enclosing queries.
func (p *Planner) lookup(sc *scope, e *sql.ColumnRef) (Expr, error) {
	name := e.Column
	if e.Table != "" {
		name = e.Table + "." + e.Column
	}
	c, err := sc.resolve(e.Table, e.Column)
	if err == nil {
		return &ColRef{ID: c.id, Name: name}, nil
	}
	var nf *errNotFound
	if !errors.As(err, &nf) {
		return nil, err
	}
	switch {
	case sc.direct != nil:
		if x, oerr := p.lookup(sc.direct, e); oerr == nil || !errors.As(oerr, &nf) {
			return x, oerr
		}
	case sc.corr != nil:
		x, oerr := p.lookup(sc.corr.outer, e)
		if oerr == nil {
			return sc.corr.ref(x, name), nil
		}
		if !errors.As(oerr, &nf) {
			return nil, oerr
		}
	}
	return nil, err
}

// bindSubquery plans a subquery as a SubPlan.
func (p *Planner) bindSubquery(sc *scope, kind SubqueryKind, x Expr, sel *sql.Select, not bool) (Expr, error) {
	sp := &SubPlan{ID: len(p.Subplans) + 1}
	p.Subplans = append(p.Subplans, sp)
	corr := &corrCtx{outer: sc}
	q, err := p.planSelect(sel, corr)
	if err != nil {
		return nil, err
	}
	if kind != SubExists && len(q.Names) != 1 {
		return nil, fmt.Errorf("subquery must return only one column, not %d", len(q.Names))
	}
	sp.Root, sp.Params, sp.ParamNames = q.Root, corr.cells, corr.names
	if p.OnSubplan != nil {
		p.OnSubplan(sp)
	}
	return &Subquery{Kind: kind, X: x, Not: not, Corr: corr.corr, Plan: sp}, nil
}

// semiJoin is a decorrelated EXISTS / NOT EXISTS / IN conjunct.
type semiJoin struct {
	kind       sql.JoinKind
	rels       []*rel
	innerConds []Expr // over the subquery's tables only
	joinConds  []Expr // mention outer columns
}

// sqlConjuncts splits a WHERE clause on AND.
func sqlConjuncts(e sql.Expr) []sql.Expr {
	if b, ok := e.(*sql.Binary); ok && b.Op == "AND" {
		return append(sqlConjuncts(b.L), sqlConjuncts(b.R)...)
	}
	return []sql.Expr{e}
}

// joinable reports whether a subquery can be turned into a semi/anti join:
// a plain SELECT ... FROM ... [WHERE ...] without aggregation, grouping,
// LIMIT or set operations.
func joinable(s *sql.Select, needOneItem bool) bool {
	if s.From == nil || len(s.Compound) > 0 || len(s.GroupBy) > 0 || s.Having != nil || s.Limit != nil || s.Offset != nil {
		return false
	}
	if needOneItem && (len(s.Items) != 1 || s.Items[0].Star) {
		return false
	}
	for _, it := range s.Items {
		agg := false
		sql.WalkExpr(it.Expr, func(e sql.Expr) {
			if f, ok := e.(*sql.FuncCall); ok && aggregateFuncs[f.Name] {
				agg = true
			}
		})
		if agg {
			return false
		}
	}
	return true
}

// trySemiJoin decorrelates one WHERE conjunct if it has the right shape.
func (p *Planner) trySemiJoin(sc *scope, c sql.Expr) (*semiJoin, error) {
	var sel *sql.Select
	var inX sql.Expr
	kind := sql.JoinSemi
	switch c := c.(type) {
	case *sql.Exists:
		sel = c.Select
	case *sql.Unary:
		if ex, ok := c.X.(*sql.Exists); ok && c.Op == "NOT" {
			sel, kind = ex.Select, sql.JoinAnti
		}
	case *sql.InSubquery:
		// NOT IN is not an anti join: a NULL on either side makes it NULL.
		if !c.Not {
			sel, inX = c.Select, c.X
		}
	}
	if sel == nil || !joinable(sel, inX != nil) {
		return nil, nil
	}
	rels, conds, isc, err := p.flatten(sel.From)
	if err != nil {
		return nil, err
	}
	isc.direct = sc
	if sel.Where != nil {
		w, err := p.bind(isc, sel.Where, false)
		if err != nil {
			return nil, err
		}
		conds = append(conds, Conjuncts(w)...)
	}
	if inX != nil {
		x, err := p.bind(sc, inX, false)
		if err != nil {
			return nil, err
		}
		y, err := p.bind(isc, sel.Items[0].Expr, false)
		if err != nil {
			return nil, err
		}
		conds = append(conds, &Binary{"=", x, y})
	}
	inner := map[ColID]bool{}
	for _, r := range rels {
		for c := range r.cols {
			inner[c] = true
		}
	}
	sj := &semiJoin{kind: kind, rels: rels}
	for _, c := range conds {
		if subset(ColumnsUsed(c), inner) {
			sj.innerConds = append(sj.innerConds, c)
		} else {
			sj.joinConds = append(sj.joinConds, c)
		}
	}
	return sj, nil
}

// planSemiJoin attaches a decorrelated subquery to the outer plan.
func (p *Planner) planSemiJoin(left Node, sj *semiJoin) (Node, error) {
	if len(sj.rels) == 1 && sj.rels[0].access != nil {
		return p.joinWithBase(sj.kind, left, sj.rels[0], sj.innerConds, sj.joinConds), nil
	}
	right, err := p.planRegion(sj.rels, sj.innerConds)
	if err != nil {
		return nil, err
	}
	return p.bestJoin(sj.kind, left, right, sj.joinConds), nil
}

// ---------------------------------------------------------------------------
// Evaluation
// ---------------------------------------------------------------------------

// maxMemo bounds the per-subquery cache of correlated results.
const maxMemo = 4096

// subResult is what one run of a subplan produced, in the form its
// expression needs.
type subResult struct {
	scalar  types.Value
	exists  bool
	set     map[string]struct{} // SubIn: encoded non-NULL values
	sawNull bool                // SubIn: the subquery returned a NULL
}

func compileOuterRef(e *OuterRef) Evaluator {
	cell := e.Cell
	return func(types.Row) (types.Value, error) { return *cell, nil }
}

func compileSubquery(e *Subquery, layout Layout) (Evaluator, error) {
	sp := e.Plan
	corr := make([]Evaluator, len(e.Corr))
	for i, c := range e.Corr {
		var err error
		if corr[i], err = Compile(c, layout); err != nil {
			return nil, err
		}
	}
	var x Evaluator
	if e.X != nil {
		var err error
		if x, err = Compile(e.X, layout); err != nil {
			return nil, err
		}
	}
	var once *subResult
	memo := map[string]*subResult{}
	var key []byte
	result := func(r types.Row) (*subResult, error) {
		if len(corr) == 0 {
			if once == nil {
				res, err := runSubplan(e.Kind, sp)
				if err != nil {
					return nil, err
				}
				once = res
			}
			return once, nil
		}
		key = key[:0]
		for i, ev := range corr {
			v, err := ev(r)
			if err != nil {
				return nil, err
			}
			*sp.Params[i] = v
			key = types.EncodeKey(key, v)
		}
		if res, ok := memo[string(key)]; ok {
			return res, nil
		}
		res, err := runSubplan(e.Kind, sp)
		if err != nil {
			return nil, err
		}
		if len(memo) >= maxMemo {
			clear(memo)
		}
		memo[string(key)] = res
		return res, nil
	}
	switch e.Kind {
	case SubScalar:
		return func(r types.Row) (types.Value, error) {
			res, err := result(r)
			if err != nil {
				return types.Null, err
			}
			return res.scalar, nil
		}, nil
	case SubExists:
		return func(r types.Row) (types.Value, error) {
			res, err := result(r)
			if err != nil {
				return types.Null, err
			}
			return types.Bool(res.exists), nil
		}, nil
	}
	not := e.Not
	var buf []byte
	return func(r types.Row) (types.Value, error) {
		v, err := x(r)
		if err != nil {
			return types.Null, err
		}
		res, err := result(r)
		if err != nil {
			return types.Null, err
		}
		// x IN (empty) is false even for a NULL x.
		if !res.exists {
			return types.Bool(not), nil
		}
		if v.IsNull() {
			return types.Null, nil
		}
		buf = types.EncodeKey(buf[:0], v)
		if _, ok := res.set[string(buf)]; ok {
			return types.Bool(!not), nil
		}
		if res.sawNull {
			return types.Null, nil
		}
		return types.Bool(not), nil
	}, nil
}

// ErrScalarSubqueryRows is returned when a scalar subquery yields more than
// one row.
var ErrScalarSubqueryRows = errors.New("more than one row returned by a subquery used as an expression")

func runSubplan(kind SubqueryKind, sp *SubPlan) (res *subResult, err error) {
	if sp.Run == nil {
		return nil, fmt.Errorf("internal: SubPlan %d has no runner", sp.ID)
	}
	it, err := sp.Run(sp.Root)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := it.Close(); err == nil {
			err = cerr
		}
	}()
	res = &subResult{}
	first, err := it.Next()
	if err != nil || first == nil {
		return res, err
	}
	res.exists = true
	switch kind {
	case SubExists:
		return res, nil
	case SubScalar:
		res.scalar = first[0]
		more, err := it.Next()
		if err != nil {
			return nil, err
		}
		if more != nil {
			return nil, ErrScalarSubqueryRows
		}
		return res, nil
	}
	res.set = map[string]struct{}{}
	var buf []byte
	for r := first; r != nil; {
		if r[0].IsNull() {
			res.sawNull = true
		} else {
			buf = types.EncodeKey(buf[:0], r[0])
			res.set[string(buf)] = struct{}{}
		}
		if r, err = it.Next(); err != nil {
			return nil, err
		}
	}
	return res, nil
}
