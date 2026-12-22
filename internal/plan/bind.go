package plan

import (
	"errors"
	"fmt"
	"strings"

	"github.com/mananbatraa/sql-query-engine/internal/catalog"
	"github.com/mananbatraa/sql-query-engine/internal/sql"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// StatsSource supplies table cardinalities to the cost model.
type StatsSource interface {
	RowCount(t *catalog.Table) (int64, error)
}

// Planner plans one statement. It is not reusable across statements.
type Planner struct {
	Cat   *catalog.Catalog
	Stats StatsSource

	// Params is where the statement's bind parameters read their values.
	// Without it, parameters are an error.
	Params *ParamSet

	// Subplans lists every subquery planned as a SubPlan, outermost first.
	// The executor attaches runners to them before the plan runs.
	Subplans []*SubPlan

	next   ColID
	origin map[ColID]colOrigin
}

type colOrigin struct {
	table *catalog.Table
	col   int // -1 for rowid
}

// New returns a planner over a catalog.
func New(cat *catalog.Catalog, stats StatsSource) *Planner {
	return &Planner{Cat: cat, Stats: stats, origin: map[ColID]colOrigin{}}
}

func (p *Planner) newCol() ColID {
	p.next++
	return p.next
}

// ---------------------------------------------------------------------------
// Scopes
// ---------------------------------------------------------------------------

type scopeCol struct {
	table  string // alias or table name
	name   string
	id     ColID
	hidden bool // rowid: resolvable by name but not part of *
}

// scope is the set of columns a name can resolve to. A scope inside a
// subquery also sees the enclosing query's columns: through corr, as
// correlated parameters (the subquery is planned separately and re-run with
// the outer values), or through direct, as plain column references (the
// subquery's tables are being joined into the outer query, as for a
// decorrelated EXISTS).
type scope struct {
	cols   []scopeCol
	corr   *corrCtx
	direct *scope
}

func (s *scope) add(o *scope) *scope {
	return &scope{cols: append(append([]scopeCol(nil), s.cols...), o.cols...), corr: s.corr, direct: s.direct}
}

// errNotFound marks a name that is not in this scope (as opposed to an
// ambiguous one), so the enclosing scope may be tried.
type errNotFound struct{ msg string }

func (e *errNotFound) Error() string { return e.msg }

func (s *scope) resolve(table, name string) (*scopeCol, error) {
	var found, hidden *scopeCol
	for i := range s.cols {
		c := &s.cols[i]
		if c.name != name || (table != "" && c.table != table) {
			continue
		}
		if c.hidden {
			if hidden == nil {
				hidden = c
			}
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("column reference %q is ambiguous", name)
		}
		found = c
	}
	if found == nil {
		found = hidden
	}
	if found == nil {
		if table != "" {
			for _, c := range s.cols {
				if c.table == table {
					return nil, &errNotFound{fmt.Sprintf("column %s.%s does not exist", table, name)}
				}
			}
			return nil, &errNotFound{fmt.Sprintf("missing FROM-clause entry for table %q", table)}
		}
		return nil, &errNotFound{fmt.Sprintf("column %q does not exist", name)}
	}
	return found, nil
}

// tableScope registers a base table under an alias and returns its access
// descriptor and scope.
func (p *Planner) tableScope(name, alias string) (TableAccess, *scope, error) {
	t, err := p.Cat.Table(name)
	if err != nil {
		return TableAccess{}, nil, err
	}
	label := alias
	if label == "" {
		label = name
	}
	acc := TableAccess{Table: t, Alias: label}
	sc := &scope{}
	for i, c := range t.Columns {
		id := p.newCol()
		p.origin[id] = colOrigin{t, i}
		acc.Cols = append(acc.Cols, id)
		sc.cols = append(sc.cols, scopeCol{table: label, name: c.Name, id: id})
	}
	rid := p.newCol()
	p.origin[rid] = colOrigin{t, -1}
	acc.Cols = append(acc.Cols, rid)
	sc.cols = append(sc.cols, scopeCol{table: label, name: "rowid", id: rid, hidden: true})
	return acc, sc, nil
}

// ---------------------------------------------------------------------------
// Expression binding
// ---------------------------------------------------------------------------

var aggregateFuncs = map[string]bool{"COUNT": true, "SUM": true, "AVG": true, "MIN": true, "MAX": true}

// scalarArity gives min and max argument counts (-1: variadic).
var scalarArity = map[string][2]int{
	"ABS": {1, 1}, "LOWER": {1, 1}, "UPPER": {1, 1}, "LENGTH": {1, 1}, "COALESCE": {1, -1},
	"IFNULL": {2, 2}, "NULLIF": {2, 2}, "ROUND": {1, 2}, "SUBSTR": {2, 3}, "SUBSTRING": {2, 3},
	"TRIM": {1, 1}, "REPLACE": {3, 3}, "TYPEOF": {1, 1},
}

// ErrAggregateMisuse is returned when an aggregate appears where it is not
// allowed (WHERE, GROUP BY, nested in another aggregate).
var ErrAggregateMisuse = errors.New("aggregate functions are not allowed here")

func (p *Planner) bind(sc *scope, e sql.Expr, allowAgg bool) (Expr, error) {
	switch e := e.(type) {
	case *sql.Literal:
		return &Const{e.Value}, nil
	case *sql.Param:
		if p.Params == nil {
			return nil, fmt.Errorf("no value bound to parameter %s", e)
		}
		return &Param{N: e.N, Set: p.Params}, nil
	case *sql.ColumnRef:
		return p.lookup(sc, e)
	case *sql.Subquery:
		return p.bindSubquery(sc, SubScalar, nil, e.Select, false)
	case *sql.Exists:
		return p.bindSubquery(sc, SubExists, nil, e.Select, false)
	case *sql.InSubquery:
		x, err := p.bind(sc, e.X, allowAgg)
		if err != nil {
			return nil, err
		}
		return p.bindSubquery(sc, SubIn, x, e.Select, e.Not)
	case *sql.Unary:
		x, err := p.bind(sc, e.X, allowAgg)
		if err != nil {
			return nil, err
		}
		return &Unary{e.Op, x}, nil
	case *sql.Binary:
		l, err := p.bind(sc, e.L, allowAgg)
		if err != nil {
			return nil, err
		}
		r, err := p.bind(sc, e.R, allowAgg)
		if err != nil {
			return nil, err
		}
		return &Binary{e.Op, l, r}, nil
	case *sql.IsNull:
		x, err := p.bind(sc, e.X, allowAgg)
		if err != nil {
			return nil, err
		}
		return &IsNull{x, e.Not}, nil
	case *sql.Between:
		x, err := p.bind(sc, e.X, allowAgg)
		if err != nil {
			return nil, err
		}
		lo, err := p.bind(sc, e.Lo, allowAgg)
		if err != nil {
			return nil, err
		}
		hi, err := p.bind(sc, e.Hi, allowAgg)
		if err != nil {
			return nil, err
		}
		var out Expr = &Binary{"AND", &Binary{">=", x, lo}, &Binary{"<=", x, hi}}
		if e.Not {
			out = &Unary{"NOT", out}
		}
		return out, nil
	case *sql.InList:
		x, err := p.bind(sc, e.X, allowAgg)
		if err != nil {
			return nil, err
		}
		in := &In{X: x, Not: e.Not}
		for _, it := range e.List {
			b, err := p.bind(sc, it, allowAgg)
			if err != nil {
				return nil, err
			}
			in.List = append(in.List, b)
		}
		return in, nil
	case *sql.Like:
		x, err := p.bind(sc, e.X, allowAgg)
		if err != nil {
			return nil, err
		}
		pat, err := p.bind(sc, e.Pattern, allowAgg)
		if err != nil {
			return nil, err
		}
		return &Like{x, pat, e.Not}, nil
	case *sql.Case:
		c := &Case{}
		var err error
		if e.Operand != nil {
			if c.Operand, err = p.bind(sc, e.Operand, allowAgg); err != nil {
				return nil, err
			}
		}
		for _, w := range e.Whens {
			cond, err := p.bind(sc, w.Cond, allowAgg)
			if err != nil {
				return nil, err
			}
			res, err := p.bind(sc, w.Result, allowAgg)
			if err != nil {
				return nil, err
			}
			c.Whens = append(c.Whens, When{cond, res})
		}
		if e.Else != nil {
			if c.Else, err = p.bind(sc, e.Else, allowAgg); err != nil {
				return nil, err
			}
		}
		return c, nil
	case *sql.Cast:
		x, err := p.bind(sc, e.X, allowAgg)
		if err != nil {
			return nil, err
		}
		return &Cast{x, e.Type}, nil
	case *sql.FuncCall:
		if aggregateFuncs[e.Name] {
			if !allowAgg {
				return nil, fmt.Errorf("%w: %s", ErrAggregateMisuse, e.Name)
			}
			if e.Star {
				if e.Name != "COUNT" {
					return nil, fmt.Errorf("%s(*) is not supported", e.Name)
				}
				return &AggCall{Fn: "COUNT"}, nil
			}
			if len(e.Args) != 1 {
				return nil, fmt.Errorf("%s takes exactly one argument", e.Name)
			}
			arg, err := p.bind(sc, e.Args[0], false)
			if err != nil {
				return nil, err
			}
			return &AggCall{Fn: e.Name, Arg: arg, Distinct: e.Distinct}, nil
		}
		ar, ok := scalarArity[e.Name]
		if !ok {
			return nil, fmt.Errorf("unknown function %s", e.Name)
		}
		if e.Star || e.Distinct {
			return nil, fmt.Errorf("%s does not take * or DISTINCT", e.Name)
		}
		if len(e.Args) < ar[0] || (ar[1] >= 0 && len(e.Args) > ar[1]) {
			return nil, fmt.Errorf("wrong number of arguments to %s", e.Name)
		}
		f := &Func{Name: e.Name}
		for _, a := range e.Args {
			b, err := p.bind(sc, a, allowAgg)
			if err != nil {
				return nil, err
			}
			f.Args = append(f.Args, b)
		}
		return f, nil
	}
	return nil, fmt.Errorf("unsupported expression %T", e)
}

// BindConst binds an expression that may not reference columns (INSERT
// VALUES, DEFAULT, LIMIT).
func (p *Planner) BindConst(e sql.Expr) (Expr, error) {
	return p.bind(&scope{}, e, false)
}

// EvalConst binds and evaluates a constant expression.
func (p *Planner) EvalConst(e sql.Expr) (types.Value, error) {
	b, err := p.BindConst(e)
	if err != nil {
		return types.Null, err
	}
	return EvalConstant(b)
}

// mapChildren rebuilds e with f applied to each direct child.
func mapChildren(e Expr, f func(Expr) (Expr, error)) (Expr, error) {
	var err error
	m := func(x Expr) Expr {
		if x == nil || err != nil {
			return x
		}
		var y Expr
		y, err = f(x)
		return y
	}
	var out Expr
	switch e := e.(type) {
	case *Unary:
		out = &Unary{e.Op, m(e.X)}
	case *Binary:
		out = &Binary{e.Op, m(e.L), m(e.R)}
	case *IsNull:
		out = &IsNull{m(e.X), e.Not}
	case *In:
		in := &In{X: m(e.X), Not: e.Not}
		for _, x := range e.List {
			in.List = append(in.List, m(x))
		}
		out = in
	case *Like:
		out = &Like{m(e.X), m(e.Pattern), e.Not}
	case *Case:
		c := &Case{Operand: m(e.Operand), Else: m(e.Else)}
		for _, w := range e.Whens {
			c.Whens = append(c.Whens, When{m(w.Cond), m(w.Result)})
		}
		out = c
	case *Cast:
		out = &Cast{m(e.X), e.Type}
	case *Func:
		f := &Func{Name: e.Name}
		for _, a := range e.Args {
			f.Args = append(f.Args, m(a))
		}
		out = f
	case *Subquery:
		sq := &Subquery{Kind: e.Kind, X: m(e.X), Not: e.Not, Plan: e.Plan}
		for _, c := range e.Corr {
			sq.Corr = append(sq.Corr, m(c))
		}
		out = sq
	default:
		out = e
	}
	return out, err
}

// itemName picks the output column name for a select item.
func itemName(it sql.SelectItem) string {
	if it.Alias != "" {
		return it.Alias
	}
	if c, ok := it.Expr.(*sql.ColumnRef); ok {
		return c.Column
	}
	s := it.Expr.String()
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") && balanced(s[1:len(s)-1]) {
		s = s[1 : len(s)-1]
	}
	return s
}

func balanced(s string) bool {
	depth := 0
	for _, c := range s {
		switch c {
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}
