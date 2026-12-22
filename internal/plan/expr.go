// Package plan turns parsed statements into physical query plans. Binding
// resolves names into column ids; rewriting pushes predicates down and splits
// them into conjuncts; physical planning chooses access paths (sequential scan,
// rowid range, secondary index), join order and join algorithms (hash join,
// index nested-loop join, nested-loop join) with a simple cost model.
package plan

import (
	"strconv"
	"strings"

	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// ColID identifies a column produced somewhere in a plan. Ids are unique within
// one query, so join reordering never confuses columns.
type ColID int

// Expr is a bound scalar expression.
type Expr interface{ String() string }

// ParamSet holds the values bound to a statement's parameters for the current
// execution.
type ParamSet struct{ Values []types.Value }

// Bound expression nodes.
type (
	// ColRef reads a column by id.
	ColRef struct {
		ID   ColID
		Name string
	}
	// Const is a constant.
	Const struct{ V types.Value }
	// Param is a bind parameter. Its value is read from Set when the
	// statement runs, so one plan serves many executions.
	Param struct {
		N   int // from 1
		Set *ParamSet
	}
	// Unary is NOT x or -x.
	Unary struct {
		Op string
		X  Expr
	}
	// Binary covers arithmetic, comparison, AND, OR and ||.
	Binary struct {
		Op   string
		L, R Expr
	}
	// IsNull is x IS [NOT] NULL.
	IsNull struct {
		X   Expr
		Not bool
	}
	// In is x [NOT] IN (list).
	In struct {
		X    Expr
		List []Expr
		Not  bool
	}
	// Like is x [NOT] LIKE pattern.
	Like struct {
		X, Pattern Expr
		Not        bool
	}
	// Case is a searched or simple CASE.
	Case struct {
		Operand Expr
		Whens   []When
		Else    Expr
	}
	// When is a CASE arm.
	When struct{ Cond, Result Expr }
	// Cast converts to a type.
	Cast struct {
		X    Expr
		Type types.Type
	}
	// Func is a scalar function call.
	Func struct {
		Name string
		Args []Expr
	}
	// AggCall is an aggregate function; it only appears inside an Aggregate
	// node's list. Arg is nil for COUNT(*).
	AggCall struct {
		Fn       string
		Arg      Expr
		Distinct bool
	}
)

func (e *ColRef) String() string { return e.Name }
func (e *Const) String() string  { return e.V.SQLLiteral() }
func (e *Param) String() string  { return "$" + strconv.Itoa(e.N) }
func (e *Unary) String() string {
	if e.Op == "NOT" {
		return "NOT " + paren(e.X)
	}
	return e.Op + paren(e.X)
}
func (e *Binary) String() string { return paren(e.L) + " " + e.Op + " " + paren(e.R) }
func (e *IsNull) String() string {
	if e.Not {
		return paren(e.X) + " IS NOT NULL"
	}
	return paren(e.X) + " IS NULL"
}
func (e *In) String() string {
	op := " IN ("
	if e.Not {
		op = " NOT IN ("
	}
	return paren(e.X) + op + joinExprs(e.List) + ")"
}
func (e *Like) String() string {
	op := " LIKE "
	if e.Not {
		op = " NOT LIKE "
	}
	return paren(e.X) + op + paren(e.Pattern)
}
func (e *Case) String() string {
	var b strings.Builder
	b.WriteString("CASE")
	if e.Operand != nil {
		b.WriteString(" " + e.Operand.String())
	}
	for _, w := range e.Whens {
		b.WriteString(" WHEN " + w.Cond.String() + " THEN " + w.Result.String())
	}
	if e.Else != nil {
		b.WriteString(" ELSE " + e.Else.String())
	}
	return b.String() + " END"
}
func (e *Cast) String() string { return "CAST(" + e.X.String() + " AS " + e.Type.String() + ")" }
func (e *Func) String() string { return e.Name + "(" + joinExprs(e.Args) + ")" }
func (e *AggCall) String() string {
	switch {
	case e.Arg == nil:
		return e.Fn + "(*)"
	case e.Distinct:
		return e.Fn + "(DISTINCT " + e.Arg.String() + ")"
	}
	return e.Fn + "(" + e.Arg.String() + ")"
}

func paren(e Expr) string {
	switch x := e.(type) {
	case *Subquery:
		if x.Kind != SubIn {
			return e.String()
		}
	case *ColRef, *Const, *Param, *Func, *AggCall, *Cast, *Case, *OuterRef:
		return e.String()
	}
	return "(" + e.String() + ")"
}

func joinExprs(es []Expr) string {
	s := make([]string, len(es))
	for i, e := range es {
		s[i] = e.String()
	}
	return strings.Join(s, ", ")
}

// Children returns the direct sub-expressions of e.
func Children(e Expr) []Expr {
	switch e := e.(type) {
	case *Unary:
		return []Expr{e.X}
	case *Binary:
		return []Expr{e.L, e.R}
	case *IsNull:
		return []Expr{e.X}
	case *In:
		return append([]Expr{e.X}, e.List...)
	case *Like:
		return []Expr{e.X, e.Pattern}
	case *Case:
		var out []Expr
		if e.Operand != nil {
			out = append(out, e.Operand)
		}
		for _, w := range e.Whens {
			out = append(out, w.Cond, w.Result)
		}
		if e.Else != nil {
			out = append(out, e.Else)
		}
		return out
	case *Cast:
		return []Expr{e.X}
	case *Func:
		return e.Args
	case *AggCall:
		if e.Arg != nil {
			return []Expr{e.Arg}
		}
	case *Subquery:
		if e.X != nil {
			return append([]Expr{e.X}, e.Corr...)
		}
		return e.Corr
	}
	return nil
}

// Walk calls fn on e and every sub-expression, pre-order.
func Walk(e Expr, fn func(Expr)) {
	if e == nil {
		return
	}
	fn(e)
	for _, c := range Children(e) {
		Walk(c, fn)
	}
}

// ColumnsUsed returns the set of column ids e reads.
func ColumnsUsed(e Expr) map[ColID]bool {
	out := map[ColID]bool{}
	Walk(e, func(x Expr) {
		if c, ok := x.(*ColRef); ok {
			out[c.ID] = true
		}
	})
	return out
}

// IsConstant reports whether e reads no columns of the current row and
// calls no aggregates. A constant expression may still need run time to
// evaluate (parameters, outer references, subqueries); see Foldable.
func IsConstant(e Expr) bool {
	constant := true
	Walk(e, func(x Expr) {
		switch x.(type) {
		case *ColRef, *AggCall:
			constant = false
		}
	})
	return constant
}

// Conjuncts splits e on AND.
func Conjuncts(e Expr) []Expr {
	if e == nil {
		return nil
	}
	if b, ok := e.(*Binary); ok && b.Op == "AND" {
		return append(Conjuncts(b.L), Conjuncts(b.R)...)
	}
	return []Expr{e}
}

// AndAll joins conjuncts with AND (nil for none).
func AndAll(es []Expr) Expr {
	var out Expr
	for _, e := range es {
		if out == nil {
			out = e
		} else {
			out = &Binary{"AND", out, e}
		}
	}
	return out
}

// Foldable reports whether e can be evaluated at plan time: it is constant
// and reads no parameters, outer references or subqueries.
func Foldable(e Expr) bool {
	foldable := true
	Walk(e, func(x Expr) {
		switch x.(type) {
		case *ColRef, *AggCall, *Param, *OuterRef, *Subquery:
			foldable = false
		}
	})
	return foldable
}
