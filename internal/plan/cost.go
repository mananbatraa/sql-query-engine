package plan

import (
	"fmt"
	"math"
	"strings"

	"github.com/mananbatraa/sql-query-engine/internal/catalog"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// Cost model constants, in units of "one sequential page read". The buffer
// pool usually holds the upper levels of every tree, so a probe is cheaper
// than a cold random read.
const (
	seqPageCost     = 1.0
	cpuRow          = 0.01   // produce or consume one row
	cpuOp           = 0.0025 // evaluate one predicate or expression
	probeCostPK     = 0.5    // descend a table's rowid tree
	probeCostIndex  = 0.5    // descend a secondary index
	fetchCost       = 0.5    // fetch one row from the table after an index hit
	defaultRows     = 1000
	rowsPerPage     = 40 // when ANALYZE has not measured it
	defaultRangeSel = 0.3
	defaultSel      = 0.33
)

func (p *Planner) tableRows(t *catalog.Table) float64 {
	if p.Stats != nil {
		if n, err := p.Stats.RowCount(t); err == nil {
			return math.Max(float64(n), 1)
		}
	}
	if st := p.Cat.Stats(t.Name); st != nil {
		return math.Max(float64(st.Rows), 1)
	}
	return defaultRows
}

func (p *Planner) tablePages(t *catalog.Table, rows float64) float64 {
	if st := p.Cat.Stats(t.Name); st != nil && st.Pages > 0 && st.Rows > 0 {
		return math.Max(1, rows*float64(st.Pages)/float64(st.Rows))
	}
	return math.Max(1, rows/rowsPerPage)
}

// ndvOf estimates the number of distinct values in a table column.
func (p *Planner) ndvOf(t *catalog.Table, col int) float64 {
	rows := p.tableRows(t)
	if col < 0 || col == t.RowIDCol {
		return rows
	}
	if st := p.Cat.Stats(t.Name); st != nil && col < len(st.Distinct) && st.Distinct[col] > 0 {
		// Scale with growth since ANALYZE, capped at the row count.
		d := float64(st.Distinct[col])
		if st.Rows > 0 && rows > float64(st.Rows) && d > 0.5*float64(st.Rows) {
			d *= rows / float64(st.Rows)
		}
		return math.Min(math.Max(d, 1), rows)
	}
	for _, ix := range p.Cat.TableIndexes(t.Name) {
		if ix.Unique && len(ix.Columns) == 1 && ix.Columns[0] == col {
			return rows
		}
	}
	return math.Max(1, rows/10)
}

func (p *Planner) ndv(e Expr) float64 {
	if c, ok := e.(*ColRef); ok {
		if o, ok := p.origin[c.ID]; ok {
			return p.ndvOf(o.table, o.col)
		}
	}
	return 0
}

func (p *Planner) groupCount(groupBy []Expr, inputRows float64) float64 {
	g := 1.0
	for _, e := range groupBy {
		d := p.ndv(e)
		if d == 0 {
			d = math.Max(1, inputRows/10)
		}
		g *= d
	}
	return math.Max(1, g)
}

// selectivity estimates the fraction of rows passing all conjuncts.
func (p *Planner) selectivity(conds []Expr) float64 {
	s := 1.0
	for _, c := range conds {
		s *= p.sel(c)
	}
	return s
}

func (p *Planner) sel(e Expr) float64 {
	switch e := e.(type) {
	case *Binary:
		switch e.Op {
		case "AND":
			return p.sel(e.L) * p.sel(e.R)
		case "OR":
			a, b := p.sel(e.L), p.sel(e.R)
			return a + b - a*b
		case "=":
			dl, dr := p.ndv(e.L), p.ndv(e.R)
			if d := math.Max(dl, dr); d > 0 {
				return 1 / d
			}
			return 0.1
		case "<>":
			if d := math.Max(p.ndv(e.L), p.ndv(e.R)); d > 0 {
				return 1 - 1/d
			}
			return 0.9
		case "<", "<=", ">", ">=":
			return defaultRangeSel
		}
	case *Unary:
		if e.Op == "NOT" {
			return 1 - p.sel(e.X)
		}
	case *IsNull:
		f := 0.05
		if c, ok := e.X.(*ColRef); ok {
			if o, ok := p.origin[c.ID]; ok && o.col >= 0 {
				if st := p.Cat.Stats(o.table.Name); st != nil && st.Rows > 0 && o.col < len(st.Nulls) {
					f = float64(st.Nulls[o.col]) / float64(st.Rows)
				}
				if o.table.Columns[o.col].NotNull {
					f = 0
				}
			}
		}
		if e.Not {
			return 1 - f
		}
		return f
	case *In:
		s := 0.1 * float64(len(e.List))
		if d := p.ndv(e.X); d > 0 {
			s = float64(len(e.List)) / d
		}
		s = math.Min(s, 1)
		if e.Not {
			return 1 - s
		}
		return s
	case *Like:
		if e.Not {
			return 0.9
		}
		return 0.1
	case *Const:
		if e.V.Truthy() {
			return 1
		}
		return 0
	}
	return defaultSel
}

// sarg is a predicate usable to bound an index range: column op constant.
// val is a Const when the constant could be folded at plan time.
type sarg struct {
	col  int // table column index, -1 for rowid
	op   string
	val  Expr
	expr Expr
}

func flipOp(op string) string {
	switch op {
	case "<":
		return ">"
	case "<=":
		return ">="
	case ">":
		return "<"
	case ">=":
		return "<="
	}
	return op
}

// sargs extracts sargable conjuncts for one table access.
func (p *Planner) sargs(acc TableAccess, conds []Expr) []sarg {
	colOf := map[ColID]int{}
	for i, id := range acc.Cols {
		if i == len(acc.Cols)-1 {
			colOf[id] = -1
		} else {
			colOf[id] = i
		}
	}
	var out []sarg
	for _, c := range conds {
		b, ok := c.(*Binary)
		if !ok {
			continue
		}
		switch b.Op {
		case "=", "<", "<=", ">", ">=":
		default:
			continue
		}
		col, other, op := b.L, b.R, b.Op
		if _, isCol := col.(*ColRef); !isCol {
			col, other, op = b.R, b.L, flipOp(b.Op)
		}
		cr, ok := col.(*ColRef)
		if !ok || !IsConstant(other) {
			continue
		}
		ci, ok := colOf[cr.ID]
		if !ok {
			continue
		}
		val := other
		if Foldable(other) {
			v, err := EvalConstant(other)
			if err != nil || v.IsNull() {
				continue
			}
			val = &Const{v}
		}
		if ci == -1 && acc.Table.RowIDCol >= 0 {
			ci = acc.Table.RowIDCol
		}
		out = append(out, sarg{col: ci, op: op, val: val, expr: c})
	}
	return out
}

// rangeFor builds the key range for one column from its sargs. When two
// bounds on the same side are both literals the tighter one wins; otherwise
// the first is kept (the filter re-checks the other).
func rangeFor(sargs []sarg, col int) (eq, lo, hi Expr, used []sarg) {
	tighter := func(cur, v Expr, sign int) bool {
		if cur == nil {
			return true
		}
		a, ok1 := cur.(*Const)
		b, ok2 := v.(*Const)
		return ok1 && ok2 && types.Compare(b.V, a.V)*sign > 0
	}
	for i := range sargs {
		s := &sargs[i]
		if s.col != col {
			continue
		}
		switch s.op {
		case "=":
			if eq == nil {
				eq = s.val
				used = append(used, *s)
			}
		case ">", ">=":
			if tighter(lo, s.val, 1) {
				lo = s.val
			}
			used = append(used, *s)
		case "<", "<=":
			if tighter(hi, s.val, -1) {
				hi = s.val
			}
			used = append(used, *s)
		}
	}
	return eq, lo, hi, used
}

func describeRange(names []string, eq []Expr, rangeCol string, lo, hi Expr) string {
	var parts []string
	for i, v := range eq {
		parts = append(parts, fmt.Sprintf("%s = %s", names[i], v.String()))
	}
	if lo != nil {
		parts = append(parts, fmt.Sprintf("%s >= %s", rangeCol, lo.String()))
	}
	if hi != nil {
		parts = append(parts, fmt.Sprintf("%s <= %s", rangeCol, hi.String()))
	}
	if len(parts) == 0 {
		return "full"
	}
	return strings.Join(parts, " AND ")
}

// accessPath picks the cheapest way to read a table with the given filters:
// a sequential scan, a rowid point/range lookup, or a secondary index scan.
// Every filter stays in the scan's Filter, so index ranges only need to be a
// superset of the qualifying rows.
func (p *Planner) accessPath(acc TableAccess, filters []Expr) Node {
	t := acc.Table
	rows := p.tableRows(t)
	pages := p.tablePages(t, rows)
	sel := p.selectivity(filters)
	outRows := math.Max(rows*sel, 0)
	filter := AndAll(filters)
	nf := float64(len(filters))

	var best Node
	seq := &SeqScan{TableAccess: acc, Filter: filter}
	seq.cols = acc.Cols
	seq.est = Estimate{Rows: outRows, Cost: pages*seqPageCost + rows*cpuRow + rows*nf*cpuOp}
	best = seq

	sargs := p.sargs(acc, filters)
	if len(sargs) == 0 {
		return best
	}
	colName := func(i int) string {
		if i < 0 {
			return "rowid"
		}
		return t.Columns[i].Name
	}
	// Rowid tree: point lookup or range.
	rowidCol := -1
	if t.RowIDCol >= 0 {
		rowidCol = t.RowIDCol
	}
	if eq, lo, hi, used := rangeFor(sargs, rowidCol); len(used) > 0 {
		r := KeyRange{}
		var matched float64
		if eq != nil {
			r.Eq = []Expr{eq}
			matched = 1
		} else {
			r.Lo, r.Hi = lo, hi
			matched = rows * p.selectivity(sargExprs(used))
		}
		r.Text = describeRange([]string{colName(rowidCol)}, r.Eq, colName(rowidCol), r.Lo, r.Hi)
		is := &IndexScan{TableAccess: acc, Range: r, Filter: residualAfter(filters, used, len(r.Eq))}
		is.cols = acc.Cols
		is.est = Estimate{Rows: outRows, Cost: probeCostPK + (matched/math.Max(rows, 1))*pages*seqPageCost + matched*(cpuRow+nf*cpuOp)}
		if is.est.Cost < best.Est().Cost {
			best = is
		}
	}
	for _, ix := range p.Cat.TableIndexes(t.Name) {
		var r KeyRange
		var used []sarg
		var names []string
		rangeCol := ""
		for _, col := range ix.Columns {
			eq, lo, hi, u := rangeFor(sargs, col)
			if eq != nil {
				r.Eq = append(r.Eq, eq)
				names = append(names, colName(col))
				for _, x := range u {
					if x.op == "=" {
						used = append(used, x)
						break
					}
				}
				continue
			}
			if lo != nil || hi != nil {
				r.Lo, r.Hi = lo, hi
				rangeCol = colName(col)
				used = append(used, u...)
			}
			break
		}
		if len(used) == 0 {
			continue
		}
		r.Text = describeRange(names, r.Eq, rangeCol, r.Lo, r.Hi)
		matched := rows * p.selectivity(sargExprs(used))
		if ix.Unique && len(r.Eq) == len(ix.Columns) {
			matched = math.Min(matched, 1)
		}
		is := &IndexScan{TableAccess: acc, Index: ix, Range: r, Filter: residualAfter(filters, used, len(r.Eq))}
		is.cols = acc.Cols
		is.est = Estimate{Rows: outRows, Cost: probeCostIndex + matched*(fetchCost+cpuRow+nf*cpuOp)}
		if is.est.Cost < best.Est().Cost {
			best = is
		}
	}
	return best
}

// residualAfter drops the equality predicates an index range enforces
// exactly (the first eqCount sargs used); range bounds stay in the filter
// because ranges are inclusive supersets.
func residualAfter(filters []Expr, used []sarg, eqCount int) Expr {
	exact := map[Expr]bool{}
	for _, s := range used {
		if s.op == "=" && eqCount > 0 {
			exact[s.expr] = true
			eqCount--
		}
	}
	var out []Expr
	for _, f := range filters {
		if !exact[f] {
			out = append(out, f)
		}
	}
	return AndAll(out)
}

func sargExprs(s []sarg) []Expr {
	out := make([]Expr, len(s))
	for i, x := range s {
		out[i] = x.expr
	}
	return out
}
