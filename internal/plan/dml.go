package plan

import (
	"github.com/mananbatraa/sql-query-engine/internal/sql"
)

// Target is the row source for UPDATE and DELETE: a scan of one table that
// yields the table's columns plus the rowid, with WHERE applied through the
// cheapest access path.
type Target struct {
	Access TableAccess
	Node   Node
	p      *Planner
	sc     *scope
}

// PlanTarget plans the scan for UPDATE/DELETE on table filtered by where.
func (p *Planner) PlanTarget(table string, where sql.Expr) (*Target, error) {
	acc, sc, err := p.tableScope(table, "")
	if err != nil {
		return nil, err
	}
	var conds []Expr
	if where != nil {
		w, err := p.bind(sc, where, false)
		if err != nil {
			return nil, err
		}
		conds = Conjuncts(w)
	}
	node, err := p.planRegion([]*rel{newBaseRel(acc)}, conds)
	if err != nil {
		return nil, err
	}
	return &Target{Access: acc, Node: node, p: p, sc: sc}, nil
}

// Bind binds an expression over the target table's columns (UPDATE SET).
func (t *Target) Bind(e sql.Expr) (Expr, error) { return t.p.bind(t.sc, e, false) }

// Layout is the row layout of the target scan's output.
func (t *Target) Layout() Layout { return LayoutOf(t.Node.Columns()) }
