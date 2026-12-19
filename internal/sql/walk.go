package sql

// WalkExpr calls fn on e and every sub-expression, pre-order. It does not
// descend into subqueries; use WalkSelects for those.
func WalkExpr(e Expr, fn func(Expr)) {
	if e == nil {
		return
	}
	fn(e)
	switch e := e.(type) {
	case *Unary:
		WalkExpr(e.X, fn)
	case *Binary:
		WalkExpr(e.L, fn)
		WalkExpr(e.R, fn)
	case *IsNull:
		WalkExpr(e.X, fn)
	case *Between:
		WalkExpr(e.X, fn)
		WalkExpr(e.Lo, fn)
		WalkExpr(e.Hi, fn)
	case *InList:
		WalkExpr(e.X, fn)
		for _, x := range e.List {
			WalkExpr(x, fn)
		}
	case *Like:
		WalkExpr(e.X, fn)
		WalkExpr(e.Pattern, fn)
	case *FuncCall:
		for _, a := range e.Args {
			WalkExpr(a, fn)
		}
	case *Case:
		WalkExpr(e.Operand, fn)
		for _, w := range e.Whens {
			WalkExpr(w.Cond, fn)
			WalkExpr(w.Result, fn)
		}
		WalkExpr(e.Else, fn)
	case *Cast:
		WalkExpr(e.X, fn)
	case *InSubquery:
		WalkExpr(e.X, fn)
	}
}

// subselects returns the SELECTs nested directly in e (not deeper).
func subselects(e Expr) []*Select {
	var out []*Select
	WalkExpr(e, func(x Expr) {
		switch x := x.(type) {
		case *Subquery:
			out = append(out, x.Select)
		case *Exists:
			out = append(out, x.Select)
		case *InSubquery:
			out = append(out, x.Select)
		}
	})
	return out
}

// WalkSelects calls fn on s and every SELECT nested in it: compound parts,
// derived tables and subqueries in any expression.
func WalkSelects(s *Select, fn func(*Select)) {
	if s == nil {
		return
	}
	fn(s)
	var exprs []Expr
	for _, it := range s.Items {
		exprs = append(exprs, it.Expr)
	}
	exprs = append(exprs, s.Where, s.Having, s.Limit, s.Offset)
	exprs = append(exprs, s.GroupBy...)
	for _, o := range s.OrderBy {
		exprs = append(exprs, o.Expr)
	}
	var from func(TableExpr)
	from = func(te TableExpr) {
		switch te := te.(type) {
		case *Join:
			from(te.Left)
			from(te.Right)
			exprs = append(exprs, te.On)
		case *DerivedTable:
			WalkSelects(te.Select, fn)
		}
	}
	from(s.From)
	for _, e := range exprs {
		for _, sub := range subselects(e) {
			WalkSelects(sub, fn)
		}
	}
	for _, c := range s.Compound {
		WalkSelects(c.Select, fn)
	}
}

// TablesRead lists the base tables a statement reads, including tables in
// subqueries, with duplicates. For INSERT, UPDATE and DELETE the target
// table is not included unless a subquery reads it.
func TablesRead(st Statement) []string {
	var out []string
	addFrom := func(s *Select) {
		var from func(TableExpr)
		from = func(te TableExpr) {
			switch te := te.(type) {
			case *TableRef:
				out = append(out, te.Name)
			case *Join:
				from(te.Left)
				from(te.Right)
			}
		}
		from(s.From)
	}
	selects := func(s *Select) { WalkSelects(s, addFrom) }
	exprs := func(es ...Expr) {
		for _, e := range es {
			for _, sub := range subselects(e) {
				selects(sub)
			}
		}
	}
	switch st := st.(type) {
	case *Select:
		selects(st)
	case *Insert:
		selects(st.Select)
		for _, r := range st.Rows {
			exprs(r...)
		}
	case *Update:
		exprs(st.Where)
		for _, a := range st.Set {
			exprs(a.Value)
		}
	case *Delete:
		exprs(st.Where)
	case *Explain:
		return TablesRead(st.Stmt)
	}
	return out
}
