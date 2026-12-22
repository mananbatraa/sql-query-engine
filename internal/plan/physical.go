package plan

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/mananbatraa/sql-query-engine/internal/catalog"
	"github.com/mananbatraa/sql-query-engine/internal/sql"
)

// Estimate is the planner's guess at a node's output size and total cost.
type Estimate struct {
	Rows float64
	Cost float64
}

// Node is a physical plan operator.
type Node interface {
	// Columns lists the ids of the columns in each output row, in order.
	Columns() []ColID
	Est() Estimate
	Children() []Node
	// Describe is the one-line EXPLAIN text for this node.
	Describe() string
}

type base struct {
	cols []ColID
	est  Estimate
}

func (b *base) Columns() []ColID { return b.cols }
func (b *base) Est() Estimate    { return b.est }

// TableAccess describes a base table read: which table, under which alias,
// and the column ids assigned to its columns (rowid last).
type TableAccess struct {
	Table *catalog.Table
	Alias string
	Cols  []ColID // len(Table.Columns)+1; the last is the rowid
}

func (t TableAccess) label() string {
	if t.Alias != "" && t.Alias != t.Table.Name {
		return t.Table.Name + " AS " + t.Alias
	}
	return t.Table.Name
}

// KeyRange describes the index entries an index scan reads: equality values
// for a prefix of the index columns, then an optional inclusive range on the
// next column. The predicates that produced it are always re-checked by the
// scan's Filter, so the range may be a superset. The bounds are constant
// expressions evaluated when the scan opens: usually literals, but also
// outer-row parameters of a correlated subquery or uncorrelated subqueries.
// A NULL bound matches nothing.
type KeyRange struct {
	Eq     []Expr
	Lo, Hi Expr
	// Text is a human-readable description for EXPLAIN.
	Text string
}

// Scan nodes.
type (
	// SeqScan reads every row of a table.
	SeqScan struct {
		base
		TableAccess
		Filter Expr
	}
	// IndexScan reads rows through an index, or through the table's own rowid
	// tree when Index is nil.
	IndexScan struct {
		base
		TableAccess
		Index  *catalog.Index
		Range  KeyRange
		Filter Expr
	}
	// Values produces a single empty row (SELECT without FROM).
	Values struct{ base }
)

// Relational nodes.
type (
	// Filter drops rows for which Pred is not true.
	Filter struct {
		base
		Input Node
		Pred  Expr
	}
	// Project computes output expressions.
	Project struct {
		base
		Input Node
		Exprs []Expr
	}
	// NestedLoopJoin materializes the right input and pairs every left row
	// with it.
	NestedLoopJoin struct {
		base
		Kind        sql.JoinKind
		Left, Right Node
		Cond        Expr
	}
	// HashJoin builds a hash table on the right input's keys and probes it
	// with the left input.
	HashJoin struct {
		base
		Kind                sql.JoinKind
		Left, Right         Node
		LeftKeys, RightKeys []Expr
		Residual            Expr
	}
	// IndexJoin looks up matching right-side rows through an index (or the
	// rowid tree) for every left row.
	IndexJoin struct {
		base
		Kind  sql.JoinKind
		Left  Node
		Right TableAccess
		Index *catalog.Index // nil: rowid tree
		// Keys are evaluated on the left row: equality values for a prefix of
		// the index columns.
		Keys        []Expr
		RightFilter Expr // on the right row alone
		Residual    Expr // on the joined row
	}
	// HashAggregate groups rows and computes aggregates. Output: group
	// values, then aggregate results.
	HashAggregate struct {
		base
		Input   Node
		GroupBy []Expr
		Aggs    []*AggCall
	}
	// Sort orders rows. With a Limit, only the first Offset+Limit rows in
	// order are kept, using a bounded heap instead of sorting everything.
	Sort struct {
		base
		Input         Node
		Keys          []SortKey
		Limit, Offset Expr
	}
	// Distinct removes duplicate rows.
	Distinct struct {
		base
		Input Node
	}
	// Limit applies LIMIT/OFFSET; either may be nil. They are constant
	// expressions evaluated when the plan opens.
	Limit struct {
		base
		Input         Node
		Limit, Offset Expr
	}
)

// SortKey is one ORDER BY key.
type SortKey struct {
	Expr Expr
	Desc bool
}

func (*SeqScan) Children() []Node          { return nil }
func (*IndexScan) Children() []Node        { return nil }
func (*Values) Children() []Node           { return nil }
func (n *Filter) Children() []Node         { return []Node{n.Input} }
func (n *Project) Children() []Node        { return []Node{n.Input} }
func (n *NestedLoopJoin) Children() []Node { return []Node{n.Left, n.Right} }
func (n *HashJoin) Children() []Node       { return []Node{n.Left, n.Right} }
func (n *IndexJoin) Children() []Node      { return []Node{n.Left} }
func (n *HashAggregate) Children() []Node  { return []Node{n.Input} }
func (n *Sort) Children() []Node           { return []Node{n.Input} }
func (n *Distinct) Children() []Node       { return []Node{n.Input} }
func (n *Limit) Children() []Node          { return []Node{n.Input} }

func withFilter(s string, f Expr) string {
	if f != nil {
		return s + " filter: " + f.String()
	}
	return s
}

func (n *SeqScan) Describe() string { return withFilter("SeqScan "+n.label(), n.Filter) }

func (n *IndexScan) Describe() string {
	via := "rowid"
	if n.Index != nil {
		via = n.Index.Name
	}
	return withFilter(fmt.Sprintf("IndexScan %s using %s (%s)", n.label(), via, n.Range.Text), n.Filter)
}

func (n *Values) Describe() string { return "Values (1 row)" }
func (n *Filter) Describe() string { return "Filter " + n.Pred.String() }
func (n *Project) Describe() string {
	return "Project " + joinExprs(n.Exprs)
}

func joinKind(k sql.JoinKind) string {
	switch k {
	case sql.JoinLeft:
		return "left"
	case sql.JoinCross:
		return "cross"
	case sql.JoinSemi:
		return "semi"
	case sql.JoinAnti:
		return "anti"
	}
	return "inner"
}

func (n *NestedLoopJoin) Describe() string {
	s := "NestedLoopJoin " + joinKind(n.Kind)
	if n.Cond != nil {
		s += " on " + n.Cond.String()
	}
	return s
}

func (n *HashJoin) Describe() string {
	conds := make([]string, len(n.LeftKeys))
	for i := range n.LeftKeys {
		conds[i] = n.LeftKeys[i].String() + " = " + n.RightKeys[i].String()
	}
	s := "HashJoin " + joinKind(n.Kind) + " on " + strings.Join(conds, " AND ")
	if n.Residual != nil {
		s += " residual: " + n.Residual.String()
	}
	return s
}

func (n *IndexJoin) Describe() string {
	via := "rowid"
	if n.Index != nil {
		via = n.Index.Name
	}
	s := fmt.Sprintf("IndexJoin %s %s using %s (key = %s)", joinKind(n.Kind), n.Right.label(), via, joinExprs(n.Keys))
	if n.RightFilter != nil {
		s += " filter: " + n.RightFilter.String()
	}
	if n.Residual != nil {
		s += " residual: " + n.Residual.String()
	}
	return s
}

func (n *HashAggregate) Describe() string {
	aggs := make([]string, len(n.Aggs))
	for i, a := range n.Aggs {
		aggs[i] = a.String()
	}
	s := "HashAggregate"
	if len(n.GroupBy) > 0 {
		s += " group by " + joinExprs(n.GroupBy)
	}
	if len(aggs) > 0 {
		s += " aggs: " + strings.Join(aggs, ", ")
	}
	return s
}

func (n *Sort) Describe() string {
	keys := make([]string, len(n.Keys))
	for i, k := range n.Keys {
		keys[i] = k.Expr.String()
		if k.Desc {
			keys[i] += " DESC"
		}
	}
	if n.Limit != nil {
		return fmt.Sprintf("TopN %s by %s", n.keep(), strings.Join(keys, ", "))
	}
	return "Sort " + strings.Join(keys, ", ")
}

// keep renders how many rows a top-N sort keeps.
func (n *Sort) keep() string {
	if n.Offset == nil {
		return n.Limit.String()
	}
	l, ok1 := n.Limit.(*Const)
	o, ok2 := n.Offset.(*Const)
	if ok1 && ok2 && l.V.I <= math.MaxInt64-o.V.I {
		return strconv.FormatInt(l.V.I+o.V.I, 10)
	}
	return n.Limit.String() + " + " + n.Offset.String()
}

func (n *Distinct) Describe() string { return "Distinct" }

func (n *Limit) Describe() string {
	s := "Limit"
	if n.Limit != nil {
		s += " " + n.Limit.String()
	}
	if c, ok := n.Offset.(*Const); n.Offset != nil && (!ok || c.V.I > 0) {
		s += " offset " + n.Offset.String()
	}
	return s
}

// Explain renders a plan tree. annotate, if non-nil, adds text after each
// node's estimate (EXPLAIN ANALYZE uses it for actual counts).
func Explain(n Node, annotate func(Node) string) string {
	var b strings.Builder
	var walk func(n Node, prefix, childPrefix string)
	walk = func(n Node, prefix, childPrefix string) {
		est := n.Est()
		line := fmt.Sprintf("%s%s  (rows=%s cost=%.2f)", prefix, n.Describe(), fmtRows(est.Rows), est.Cost)
		if annotate != nil {
			line += " " + annotate(n)
		}
		b.WriteString(line + "\n")
		kids := n.Children()
		for i, k := range kids {
			if i == len(kids)-1 {
				walk(k, childPrefix+"└─ ", childPrefix+"   ")
			} else {
				walk(k, childPrefix+"├─ ", childPrefix+"│  ")
			}
		}
	}
	walk(n, "", "")
	return strings.TrimRight(b.String(), "\n")
}

func fmtRows(r float64) string {
	if r >= 10 || r == float64(int64(r)) {
		return fmt.Sprintf("%.0f", r)
	}
	return fmt.Sprintf("%.1f", r)
}
