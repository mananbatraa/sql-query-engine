package plan

import (
	"fmt"
	"math"

	"github.com/mananbatraa/sql-query-engine/internal/sql"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// SetOp combines two inputs with UNION [ALL], INTERSECT or EXCEPT. Rows are
// compared by their encoded keys, so NULLs are equal to each other here (as
// in DISTINCT) and 1 equals 1.0.
type SetOp struct {
	base
	Op          sql.SetOp
	Left, Right Node
}

// Children returns both inputs.
func (n *SetOp) Children() []Node { return []Node{n.Left, n.Right} }

// Describe is the EXPLAIN line.
func (n *SetOp) Describe() string {
	switch n.Op {
	case sql.UnionAll:
		return "Append (UNION ALL)"
	case sql.Union:
		return "HashSetOp UNION"
	case sql.Intersect:
		return "HashSetOp INTERSECT"
	}
	return "HashSetOp EXCEPT"
}

// planCompound plans core op core op ... with ORDER BY / LIMIT over the
// combined rows. ORDER BY terms name output columns, by name or position.
func (p *Planner) planCompound(s *sql.Select, corr *corrCtx) (*Query, error) {
	first := *s
	first.Compound, first.OrderBy, first.Limit, first.Offset = nil, nil, nil, nil
	q, err := p.planSelect(&first, corr)
	if err != nil {
		return nil, err
	}
	root, names := q.Root, q.Names
	for _, part := range s.Compound {
		rq, err := p.planSelect(part.Select, corr)
		if err != nil {
			return nil, err
		}
		if len(rq.Names) != len(names) {
			return nil, fmt.Errorf("each %s query must have the same number of columns (%d vs %d)", part.Op, len(names), len(rq.Names))
		}
		n := &SetOp{Op: part.Op, Left: root, Right: rq.Root}
		for range names {
			n.cols = append(n.cols, p.newCol())
		}
		l, r := root.Est(), rq.Root.Est()
		rows := l.Rows + r.Rows
		switch part.Op {
		case sql.Union:
			rows = math.Max(l.Rows, r.Rows) + 0.5*math.Min(l.Rows, r.Rows)
		case sql.Intersect:
			rows = 0.5 * math.Min(l.Rows, r.Rows)
		case sql.Except:
			rows = 0.5 * l.Rows
		}
		n.est = Estimate{Rows: math.Max(rows, 1), Cost: l.Cost + r.Cost + (l.Rows+r.Rows)*cpuRow}
		root = n
	}
	cols := root.Columns()
	var keys []SortKey
	for _, o := range s.OrderBy {
		pos := -1
		switch x := o.Expr.(type) {
		case *sql.Literal:
			if x.Value.K == types.KindInt && x.Value.I >= 1 && int(x.Value.I) <= len(names) {
				pos = int(x.Value.I) - 1
			}
		case *sql.ColumnRef:
			if x.Table == "" {
				for i, n := range names {
					if n == x.Column {
						pos = i
						break
					}
				}
			}
		}
		if pos < 0 {
			return nil, fmt.Errorf("ORDER BY term %s does not match any column of the compound query", o.Expr)
		}
		keys = append(keys, SortKey{Expr: &ColRef{ID: cols[pos], Name: names[pos]}, Desc: o.Desc})
	}
	if root, err = p.sortLimit(root, keys, s); err != nil {
		return nil, err
	}
	return &Query{Root: root, Names: names}, nil
}
