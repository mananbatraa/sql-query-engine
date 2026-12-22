package plan

import (
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// Evaluator computes an expression over one input row.
type Evaluator func(types.Row) (types.Value, error)

// Layout maps column ids to positions in an input row.
type Layout map[ColID]int

// LayoutOf builds the layout for a node's output columns.
func LayoutOf(cols []ColID) Layout {
	l := make(Layout, len(cols))
	for i, c := range cols {
		l[c] = i
	}
	return l
}

// EvalConstant evaluates an expression that reads no columns.
func EvalConstant(e Expr) (types.Value, error) {
	ev, err := Compile(e, Layout{})
	if err != nil {
		return types.Null, err
	}
	return ev(nil)
}

// Compile turns a bound expression into a closure. Column references are
// resolved against layout once, here, not per row.
func Compile(e Expr, layout Layout) (Evaluator, error) {
	switch e := e.(type) {
	case *Const:
		v := e.V
		return func(types.Row) (types.Value, error) { return v, nil }, nil
	case *Param:
		set, i := e.Set, e.N-1
		return func(types.Row) (types.Value, error) {
			if i >= len(set.Values) {
				return types.Null, fmt.Errorf("no value bound to parameter $%d", i+1)
			}
			return set.Values[i], nil
		}, nil
	case *ColRef:
		i, ok := layout[e.ID]
		if !ok {
			return nil, fmt.Errorf("internal: column %s not available here", e.Name)
		}
		return func(r types.Row) (types.Value, error) { return r[i], nil }, nil
	case *Unary:
		x, err := Compile(e.X, layout)
		if err != nil {
			return nil, err
		}
		if e.Op == "NOT" {
			return func(r types.Row) (types.Value, error) {
				v, err := x(r)
				if err != nil || v.IsNull() {
					return types.Null, err
				}
				return types.Bool(!v.Truthy()), nil
			}, nil
		}
		return func(r types.Row) (types.Value, error) {
			v, err := x(r)
			if err != nil {
				return types.Null, err
			}
			return types.Negate(v)
		}, nil
	case *Binary:
		return compileBinary(e, layout)
	case *IsNull:
		x, err := Compile(e.X, layout)
		if err != nil {
			return nil, err
		}
		not := e.Not
		return func(r types.Row) (types.Value, error) {
			v, err := x(r)
			if err != nil {
				return types.Null, err
			}
			return types.Bool(v.IsNull() != not), nil
		}, nil
	case *In:
		x, err := Compile(e.X, layout)
		if err != nil {
			return nil, err
		}
		list := make([]Evaluator, len(e.List))
		for i, it := range e.List {
			if list[i], err = Compile(it, layout); err != nil {
				return nil, err
			}
		}
		not := e.Not
		return func(r types.Row) (types.Value, error) {
			v, err := x(r)
			if err != nil || v.IsNull() {
				return types.Null, err
			}
			sawNull := false
			for _, it := range list {
				w, err := it(r)
				if err != nil {
					return types.Null, err
				}
				if w.IsNull() {
					sawNull = true
					continue
				}
				if types.Compare(v, w) == 0 {
					return types.Bool(!not), nil
				}
			}
			if sawNull {
				return types.Null, nil
			}
			return types.Bool(not), nil
		}, nil
	case *Like:
		x, err := Compile(e.X, layout)
		if err != nil {
			return nil, err
		}
		pat, err := Compile(e.Pattern, layout)
		if err != nil {
			return nil, err
		}
		not := e.Not
		return func(r types.Row) (types.Value, error) {
			v, err := x(r)
			if err != nil {
				return types.Null, err
			}
			p, err := pat(r)
			if err != nil {
				return types.Null, err
			}
			if v.IsNull() || p.IsNull() {
				return types.Null, nil
			}
			return types.Bool(MatchLike(v.String(), p.String()) != not), nil
		}, nil
	case *Case:
		return compileCase(e, layout)
	case *OuterRef:
		return compileOuterRef(e), nil
	case *Subquery:
		return compileSubquery(e, layout)
	case *Cast:
		x, err := Compile(e.X, layout)
		if err != nil {
			return nil, err
		}
		t := e.Type
		return func(r types.Row) (types.Value, error) {
			v, err := x(r)
			if err != nil {
				return types.Null, err
			}
			if t == types.TypeInt && v.K == types.KindFloat {
				return types.Coerce(types.Float(math.Trunc(v.F)), t)
			}
			return types.Coerce(v, t)
		}, nil
	case *Func:
		return compileFunc(e, layout)
	case *AggCall:
		return nil, fmt.Errorf("internal: aggregate %s outside aggregation", e)
	}
	return nil, fmt.Errorf("internal: cannot compile %T", e)
}

func compileBinary(e *Binary, layout Layout) (Evaluator, error) {
	l, err := Compile(e.L, layout)
	if err != nil {
		return nil, err
	}
	r, err := Compile(e.R, layout)
	if err != nil {
		return nil, err
	}
	switch e.Op {
	case "AND":
		return func(row types.Row) (types.Value, error) {
			a, err := l(row)
			if err != nil {
				return types.Null, err
			}
			if !a.IsNull() && !a.Truthy() {
				return types.Bool(false), nil
			}
			b, err := r(row)
			if err != nil {
				return types.Null, err
			}
			if !b.IsNull() && !b.Truthy() {
				return types.Bool(false), nil
			}
			if a.IsNull() || b.IsNull() {
				return types.Null, nil
			}
			return types.Bool(true), nil
		}, nil
	case "OR":
		return func(row types.Row) (types.Value, error) {
			a, err := l(row)
			if err != nil {
				return types.Null, err
			}
			if a.Truthy() {
				return types.Bool(true), nil
			}
			b, err := r(row)
			if err != nil {
				return types.Null, err
			}
			if b.Truthy() {
				return types.Bool(true), nil
			}
			if a.IsNull() || b.IsNull() {
				return types.Null, nil
			}
			return types.Bool(false), nil
		}, nil
	}
	var op func(a, b types.Value) (types.Value, error)
	switch e.Op {
	case "+", "-", "*", "/", "%":
		c := e.Op[0]
		op = func(a, b types.Value) (types.Value, error) { return types.Arith(c, a, b) }
	case "||":
		op = func(a, b types.Value) (types.Value, error) { return types.Text(a.String() + b.String()), nil }
	case "=":
		op = func(a, b types.Value) (types.Value, error) { return types.Bool(types.Compare(a, b) == 0), nil }
	case "<>":
		op = func(a, b types.Value) (types.Value, error) { return types.Bool(types.Compare(a, b) != 0), nil }
	case "<":
		op = func(a, b types.Value) (types.Value, error) { return types.Bool(types.Compare(a, b) < 0), nil }
	case "<=":
		op = func(a, b types.Value) (types.Value, error) { return types.Bool(types.Compare(a, b) <= 0), nil }
	case ">":
		op = func(a, b types.Value) (types.Value, error) { return types.Bool(types.Compare(a, b) > 0), nil }
	case ">=":
		op = func(a, b types.Value) (types.Value, error) { return types.Bool(types.Compare(a, b) >= 0), nil }
	default:
		return nil, fmt.Errorf("unknown operator %s", e.Op)
	}
	return func(row types.Row) (types.Value, error) {
		a, err := l(row)
		if err != nil {
			return types.Null, err
		}
		b, err := r(row)
		if err != nil {
			return types.Null, err
		}
		if a.IsNull() || b.IsNull() {
			return types.Null, nil
		}
		return op(a, b)
	}, nil
}

func compileCase(e *Case, layout Layout) (Evaluator, error) {
	var operand, els Evaluator
	var err error
	if e.Operand != nil {
		if operand, err = Compile(e.Operand, layout); err != nil {
			return nil, err
		}
	}
	if e.Else != nil {
		if els, err = Compile(e.Else, layout); err != nil {
			return nil, err
		}
	}
	conds := make([]Evaluator, len(e.Whens))
	results := make([]Evaluator, len(e.Whens))
	for i, w := range e.Whens {
		if conds[i], err = Compile(w.Cond, layout); err != nil {
			return nil, err
		}
		if results[i], err = Compile(w.Result, layout); err != nil {
			return nil, err
		}
	}
	return func(r types.Row) (types.Value, error) {
		var op types.Value
		if operand != nil {
			var err error
			if op, err = operand(r); err != nil {
				return types.Null, err
			}
		}
		for i, c := range conds {
			v, err := c(r)
			if err != nil {
				return types.Null, err
			}
			match := false
			if operand != nil {
				match = !op.IsNull() && !v.IsNull() && types.Compare(op, v) == 0
			} else {
				match = v.Truthy()
			}
			if match {
				return results[i](r)
			}
		}
		if els != nil {
			return els(r)
		}
		return types.Null, nil
	}, nil
}

func compileFunc(e *Func, layout Layout) (Evaluator, error) {
	args := make([]Evaluator, len(e.Args))
	for i, a := range e.Args {
		var err error
		if args[i], err = Compile(a, layout); err != nil {
			return nil, err
		}
	}
	name := e.Name
	// COALESCE evaluates lazily.
	if name == "COALESCE" || name == "IFNULL" {
		return func(r types.Row) (types.Value, error) {
			for _, a := range args {
				v, err := a(r)
				if err != nil || !v.IsNull() {
					return v, err
				}
			}
			return types.Null, nil
		}, nil
	}
	return func(r types.Row) (types.Value, error) {
		vals := make([]types.Value, len(args))
		for i, a := range args {
			v, err := a(r)
			if err != nil {
				return types.Null, err
			}
			vals[i] = v
		}
		return callScalar(name, vals)
	}, nil
}

func callScalar(name string, v []types.Value) (types.Value, error) {
	if name == "TYPEOF" {
		return types.Text(strings.ToLower(v[0].K.String())), nil
	}
	if name == "NULLIF" {
		if !v[0].IsNull() && !v[1].IsNull() && types.Compare(v[0], v[1]) == 0 {
			return types.Null, nil
		}
		return v[0], nil
	}
	for _, x := range v {
		if x.IsNull() {
			return types.Null, nil
		}
	}
	switch name {
	case "ABS":
		switch v[0].K {
		case types.KindInt:
			if v[0].I < 0 {
				return types.Negate(v[0])
			}
			return v[0], nil
		case types.KindFloat:
			return types.Float(math.Abs(v[0].F)), nil
		}
		return types.Null, fmt.Errorf("ABS needs a number")
	case "LOWER":
		return types.Text(strings.ToLower(v[0].String())), nil
	case "UPPER":
		return types.Text(strings.ToUpper(v[0].String())), nil
	case "LENGTH":
		return types.Int(int64(utf8.RuneCountInString(v[0].String()))), nil
	case "TRIM":
		return types.Text(strings.TrimSpace(v[0].String())), nil
	case "REPLACE":
		return types.Text(strings.ReplaceAll(v[0].String(), v[1].String(), v[2].String())), nil
	case "ROUND":
		if !v[0].IsNumeric() {
			return types.Null, fmt.Errorf("ROUND needs a number")
		}
		digits := int64(0)
		if len(v) > 1 {
			if v[1].K != types.KindInt {
				return types.Null, fmt.Errorf("ROUND digits must be an integer")
			}
			digits = v[1].I
		}
		if v[0].K == types.KindInt && digits >= 0 {
			return v[0], nil
		}
		scale := math.Pow(10, float64(digits))
		return types.Float(math.Round(v[0].AsFloat()*scale) / scale), nil
	case "SUBSTR", "SUBSTRING":
		runes := []rune(v[0].String())
		if v[1].K != types.KindInt || (len(v) > 2 && v[2].K != types.KindInt) {
			return types.Null, fmt.Errorf("%s positions must be integers", name)
		}
		start := v[1].I - 1 // SQL is 1-based
		end := int64(len(runes))
		if len(v) > 2 {
			end = start + v[2].I
		}
		start = max(start, 0)
		end = min(end, int64(len(runes)))
		if start >= end {
			return types.Text(""), nil
		}
		return types.Text(string(runes[start:end])), nil
	}
	return types.Null, fmt.Errorf("unknown function %s", name)
}

// MatchLike implements SQL LIKE: % matches any run, _ any single character.
// Matching is case-sensitive.
func MatchLike(s, pattern string) bool {
	sr, pr := []rune(s), []rune(pattern)
	// Iterative wildcard matching with backtracking to the last %.
	si, pi, star, mark := 0, 0, -1, 0
	for si < len(sr) {
		switch {
		case pi < len(pr) && (pr[pi] == '_' || pr[pi] == sr[si]):
			si++
			pi++
		case pi < len(pr) && pr[pi] == '%':
			star, mark = pi, si
			pi++
		case star >= 0:
			pi = star + 1
			mark++
			si = mark
		default:
			return false
		}
	}
	for pi < len(pr) && pr[pi] == '%' {
		pi++
	}
	return pi == len(pr)
}
