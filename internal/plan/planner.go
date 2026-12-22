package plan

import (
	"fmt"
	"math"
	"math/bits"
	"slices"

	"github.com/mananbatraa/sql-query-engine/internal/catalog"
	"github.com/mananbatraa/sql-query-engine/internal/sql"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// Query is a planned SELECT.
type Query struct {
	Root  Node
	Names []string
}

// rel is one input of a join region: either a base table whose access path
// is chosen once its filters are known, or a LEFT JOIN, which is planned as a
// unit (it is not reordered with its neighbours) once the filters that can be
// pushed into its preserved side are known.
type rel struct {
	access *TableAccess
	lj     *leftJoin
	node   Node // a derived table (subquery in FROM), already planned
	cols   map[ColID]bool
}

// leftJoin is a deferred LEFT JOIN: its inputs and conditions, planned when
// the enclosing region knows which WHERE conjuncts apply to it.
type leftJoin struct {
	lrels, rrels   []*rel
	lconds, rconds []Expr
	joinConds      []Expr
	leftCols       map[ColID]bool
}

func newBaseRel(acc TableAccess) *rel {
	r := &rel{access: &acc, cols: map[ColID]bool{}}
	for _, c := range acc.Cols {
		r.cols[c] = true
	}
	return r
}

func newLeftJoinRel(lj *leftJoin, rightCols map[ColID]bool) *rel {
	r := &rel{lj: lj, cols: map[ColID]bool{}}
	for c := range lj.leftCols {
		r.cols[c] = true
	}
	for c := range rightCols {
		r.cols[c] = true
	}
	return r
}

// planLeftJoin plans a deferred LEFT JOIN. pushed are WHERE conjuncts over
// the preserved (left) side only: filtering the left input first is
// equivalent, because a left row that fails them would be discarded with all
// its padded or matched output rows anyway.
func (p *Planner) planLeftJoin(lj *leftJoin, pushed []Expr) (Node, error) {
	left, err := p.planRegion(lj.lrels, append(slices.Clone(lj.lconds), pushed...))
	if err != nil {
		return nil, err
	}
	if len(lj.rrels) == 1 && lj.rrels[0].access != nil {
		return p.joinWithBase(sql.JoinLeft, left, lj.rrels[0], lj.rconds, lj.joinConds), nil
	}
	right, err := p.planRegion(lj.rrels, lj.rconds)
	if err != nil {
		return nil, err
	}
	return p.bestJoin(sql.JoinLeft, left, right, lj.joinConds), nil
}

// PlanSelect plans a SELECT statement.
func (p *Planner) PlanSelect(s *sql.Select) (*Query, error) {
	return p.planSelect(s, nil)
}

// planSelect plans a query; corr is non-nil for a subquery planned as a
// SubPlan, whose scope then reaches the enclosing query's columns.
func (p *Planner) planSelect(s *sql.Select, corr *corrCtx) (*Query, error) {
	if len(s.Compound) > 0 {
		return p.planCompound(s, corr)
	}
	var root Node
	sc := &scope{corr: corr}
	var conds []Expr
	if s.From == nil {
		root = &Values{base{est: Estimate{Rows: 1}}}
	} else {
		rels, fromConds, fsc, err := p.flatten(s.From)
		if err != nil {
			return nil, err
		}
		sc = fsc
		sc.corr = corr
		conds = fromConds
		var semis []*semiJoin
		if s.Where != nil {
			var rest []sql.Expr
			for _, c := range sqlConjuncts(s.Where) {
				sj, err := p.trySemiJoin(sc, c)
				if err != nil {
					return nil, err
				}
				if sj != nil {
					semis = append(semis, sj)
				} else {
					rest = append(rest, c)
				}
			}
			for _, c := range rest {
				w, err := p.bind(sc, c, false)
				if err != nil {
					return nil, err
				}
				conds = append(conds, Conjuncts(w)...)
			}
		}
		if root, err = p.planRegion(rels, conds); err != nil {
			return nil, err
		}
		for _, sj := range semis {
			if root, err = p.planSemiJoin(root, sj); err != nil {
				return nil, err
			}
		}
	}
	if s.From == nil && s.Where != nil {
		w, err := p.bind(sc, s.Where, false)
		if err != nil {
			return nil, err
		}
		root = p.filter(root, Conjuncts(w))
	}

	// Select list (with * expansion), bound against the FROM scope.
	type item struct {
		expr Expr
		name string
	}
	var items []item
	hasAgg := len(s.GroupBy) > 0 || s.Having != nil
	for _, it := range s.Items {
		if it.Star {
			n := 0
			for _, c := range sc.cols {
				if c.hidden || (it.StarTable != "" && c.table != it.StarTable) {
					continue
				}
				items = append(items, item{&ColRef{ID: c.id, Name: c.name}, c.name})
				n++
			}
			if n == 0 {
				if it.StarTable != "" {
					return nil, fmt.Errorf("missing FROM-clause entry for table %q", it.StarTable)
				}
				return nil, fmt.Errorf("SELECT * with no tables")
			}
			continue
		}
		e, err := p.bind(sc, it.Expr, true)
		if err != nil {
			return nil, err
		}
		if containsAgg(e) {
			hasAgg = true
		}
		items = append(items, item{e, itemName(it)})
	}

	// ORDER BY terms are resolved before aggregation rewriting so they can
	// refer to select-list aliases and positions.
	type orderRef struct {
		pos  int  // index into items, or -1
		expr Expr // bound expression when pos < 0
		desc bool
	}
	var orders []orderRef
	for _, o := range s.OrderBy {
		ref := orderRef{pos: -1, desc: o.Desc}
		switch x := o.Expr.(type) {
		case *sql.Literal:
			if x.Value.K == types.KindInt {
				if x.Value.I < 1 || int(x.Value.I) > len(items) {
					return nil, fmt.Errorf("ORDER BY position %d is not in select list", x.Value.I)
				}
				ref.pos = int(x.Value.I) - 1
			}
		case *sql.ColumnRef:
			if x.Table == "" {
				for i, it := range s.Items {
					if it.Alias == x.Column {
						ref.pos = i
						break
					}
				}
				if ref.pos >= 0 && starBefore(s.Items, ref.pos) {
					ref.pos = -1 // positions shift after * expansion; bind normally
				}
			}
		}
		if ref.pos < 0 {
			e, err := p.bind(sc, o.Expr, true)
			if err != nil {
				return nil, err
			}
			if containsAgg(e) {
				hasAgg = true
			}
			ref.expr = e
		}
		orders = append(orders, ref)
	}

	if hasAgg {
		groupBy := make([]Expr, len(s.GroupBy))
		for i, g := range s.GroupBy {
			e, err := p.bind(sc, g, false)
			if err != nil {
				return nil, err
			}
			groupBy[i] = e
		}
		ag := &aggRewriter{p: p, groupBy: groupBy}
		for i := range groupBy {
			ag.groupIDs = append(ag.groupIDs, p.newCol())
			ag.groupStr = append(ag.groupStr, groupBy[i].String())
		}
		for i := range items {
			e, err := ag.rewrite(items[i].expr)
			if err != nil {
				return nil, err
			}
			items[i].expr = e
		}
		for i := range orders {
			if orders[i].expr != nil {
				e, err := ag.rewrite(orders[i].expr)
				if err != nil {
					return nil, err
				}
				orders[i].expr = e
			}
		}
		var having Expr
		if s.Having != nil {
			h, err := p.bind(sc, s.Having, true)
			if err != nil {
				return nil, err
			}
			if having, err = ag.rewrite(h); err != nil {
				return nil, err
			}
		}
		agg := &HashAggregate{Input: root, GroupBy: groupBy, Aggs: ag.aggs}
		agg.cols = append(append([]ColID{}, ag.groupIDs...), ag.aggIDs...)
		groups := 1.0
		if len(groupBy) > 0 {
			groups = math.Min(root.Est().Rows, p.groupCount(groupBy, root.Est().Rows))
		}
		agg.est = Estimate{Rows: groups, Cost: root.Est().Cost + root.Est().Rows*cpuRow*float64(1+len(ag.aggs))}
		root = agg
		if having != nil {
			root = p.filter(root, Conjuncts(having))
		}
	}

	// Projection: select items plus hidden ORDER BY columns.
	proj := &Project{Input: root}
	names := make([]string, 0, len(items))
	strIndex := map[string]int{}
	for i, it := range items {
		proj.Exprs = append(proj.Exprs, it.expr)
		proj.cols = append(proj.cols, p.newCol())
		names = append(names, it.name)
		if _, dup := strIndex[it.expr.String()]; !dup {
			strIndex[it.expr.String()] = i
		}
	}
	var keys []SortKey
	hidden := 0
	for _, o := range orders {
		pos := o.pos
		if pos < 0 {
			if i, ok := strIndex[o.expr.String()]; ok {
				pos = i
			} else {
				if s.Distinct {
					return nil, fmt.Errorf("for SELECT DISTINCT, ORDER BY expressions must appear in select list")
				}
				proj.Exprs = append(proj.Exprs, o.expr)
				proj.cols = append(proj.cols, p.newCol())
				pos = len(proj.Exprs) - 1
				strIndex[o.expr.String()] = pos
				hidden++
			}
		}
		keys = append(keys, SortKey{Expr: &ColRef{ID: proj.cols[pos], Name: exprLabel(proj.Exprs[pos], names, pos)}, Desc: o.desc})
	}
	proj.est = Estimate{Rows: root.Est().Rows, Cost: root.Est().Cost + root.Est().Rows*cpuOp*float64(len(proj.Exprs))}
	root = proj
	if s.Distinct {
		d := &Distinct{Input: root}
		d.cols = root.Columns()
		d.est = Estimate{Rows: math.Max(1, root.Est().Rows*0.5), Cost: root.Est().Cost + root.Est().Rows*cpuRow}
		root = d
	}
	var err error
	if root, err = p.sortLimit(root, keys, s); err != nil {
		return nil, err
	}
	if hidden > 0 {
		trim := &Project{Input: root}
		n := len(items)
		for i := range n {
			trim.Exprs = append(trim.Exprs, &ColRef{ID: proj.cols[i], Name: names[i]})
			trim.cols = append(trim.cols, p.newCol())
		}
		trim.est = root.Est()
		root = trim
	}
	return &Query{Root: root, Names: names}, nil
}

// sortLimit adds ORDER BY (keys) and LIMIT/OFFSET on top of root.
func (p *Planner) sortLimit(root Node, keys []SortKey, s *sql.Select) (Node, error) {
	limit, err := p.rowCountExpr(s.Limit, "LIMIT")
	if err != nil {
		return nil, err
	}
	offset, err := p.rowCountExpr(s.Offset, "OFFSET")
	if err != nil {
		return nil, err
	}
	if len(keys) > 0 {
		srt := &Sort{Input: root, Keys: keys}
		srt.cols = root.Columns()
		n := math.Max(root.Est().Rows, 1)
		kept := n
		if limit != nil {
			// ORDER BY ... LIMIT: keep only offset+limit rows in a heap.
			srt.Limit, srt.Offset = limit, offset
			kept = math.Min(n, estCount(limit, n)+estCount(offset, 0))
		}
		srt.est = Estimate{Rows: math.Min(root.Est().Rows, kept), Cost: root.Est().Cost + n*math.Log2(kept+2)*cpuOp}
		root = srt
	}
	if limit != nil || offset != nil {
		lim := &Limit{Input: root, Limit: limit, Offset: offset}
		lim.cols = root.Columns()
		rows := math.Max(0, root.Est().Rows-estCount(offset, 0))
		if limit != nil {
			rows = math.Min(rows, estCount(limit, rows))
		}
		lim.est = Estimate{Rows: rows, Cost: root.Est().Cost}
		root = lim
	}
	return root, nil
}

func starBefore(items []sql.SelectItem, pos int) bool {
	for _, it := range items[:pos] {
		if it.Star {
			return true
		}
	}
	return false
}

func exprLabel(e Expr, names []string, pos int) string {
	if pos < len(names) {
		return names[pos]
	}
	return e.String()
}

// rowCountExpr binds a LIMIT or OFFSET expression. A constant is checked and
// folded now; one with parameters or subqueries is evaluated by RowCount when
// the statement runs.
func (p *Planner) rowCountExpr(e sql.Expr, what string) (Expr, error) {
	if e == nil {
		return nil, nil
	}
	b, err := p.BindConst(e)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if !Foldable(b) {
		return b, nil
	}
	v, err := EvalConstant(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if _, err := RowCount(v, what); err != nil {
		return nil, err
	}
	return &Const{v}, nil
}

// RowCount checks the value of a LIMIT or OFFSET (what names which).
func RowCount(v types.Value, what string) (int64, error) {
	if v.K != types.KindInt || v.I < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer", what)
	}
	return v.I, nil
}

// estCount is the planner's guess at a LIMIT or OFFSET: its value if known,
// unset if there is none, and otherwise 10% of unset (like PostgreSQL).
func estCount(e Expr, unset float64) float64 {
	switch e := e.(type) {
	case nil:
		return unset
	case *Const:
		return float64(e.V.I)
	}
	return math.Max(1, unset*0.1)
}

func containsAgg(e Expr) bool {
	found := false
	Walk(e, func(x Expr) {
		if _, ok := x.(*AggCall); ok {
			found = true
		}
	})
	return found
}

type aggRewriter struct {
	p        *Planner
	groupBy  []Expr
	groupIDs []ColID
	groupStr []string
	aggs     []*AggCall
	aggIDs   []ColID
}

func (a *aggRewriter) rewrite(e Expr) (Expr, error) {
	s := e.String()
	for i, g := range a.groupStr {
		if g == s {
			return &ColRef{ID: a.groupIDs[i], Name: s}, nil
		}
	}
	// t.c and c name the same column: match column references by id.
	if c, ok := e.(*ColRef); ok {
		for i, g := range a.groupBy {
			if gc, ok := g.(*ColRef); ok && gc.ID == c.ID {
				return &ColRef{ID: a.groupIDs[i], Name: s}, nil
			}
		}
	}
	switch x := e.(type) {
	case *AggCall:
		for i, existing := range a.aggs {
			if existing.String() == s {
				return &ColRef{ID: a.aggIDs[i], Name: s}, nil
			}
		}
		a.aggs = append(a.aggs, x)
		id := a.p.newCol()
		a.aggIDs = append(a.aggIDs, id)
		return &ColRef{ID: id, Name: s}, nil
	case *ColRef:
		return nil, fmt.Errorf("column %s must appear in the GROUP BY clause or be used in an aggregate function", x.Name)
	}
	return mapChildren(e, a.rewrite)
}

// flatten turns a FROM clause into join-region inputs plus join conditions.
// Inner and cross joins are flattened so their order can be chosen; a LEFT
// JOIN is planned as a unit.
func (p *Planner) flatten(te sql.TableExpr) ([]*rel, []Expr, *scope, error) {
	switch te := te.(type) {
	case *sql.TableRef:
		acc, sc, err := p.tableScope(te.Name, te.Alias)
		if err != nil {
			return nil, nil, nil, err
		}
		return []*rel{newBaseRel(acc)}, nil, sc, nil
	case *sql.DerivedTable:
		q, err := p.planSelect(te.Select, nil)
		if err != nil {
			return nil, nil, nil, err
		}
		r := &rel{node: q.Root, cols: map[ColID]bool{}}
		sc := &scope{}
		for i, id := range q.Root.Columns() {
			r.cols[id] = true
			sc.cols = append(sc.cols, scopeCol{table: te.Alias, name: q.Names[i], id: id})
		}
		return []*rel{r}, nil, sc, nil
	case *sql.Join:
		lrels, lconds, lsc, err := p.flatten(te.Left)
		if err != nil {
			return nil, nil, nil, err
		}
		rrels, rconds, rsc, err := p.flatten(te.Right)
		if err != nil {
			return nil, nil, nil, err
		}
		sc := lsc.add(rsc)
		if err := checkDuplicateAliases(sc); err != nil {
			return nil, nil, nil, err
		}
		var on []Expr
		if te.On != nil {
			b, err := p.bind(sc, te.On, false)
			if err != nil {
				return nil, nil, nil, err
			}
			on = Conjuncts(b)
		}
		if te.Kind != sql.JoinLeft {
			conds := append(append(lconds, rconds...), on...)
			return append(lrels, rrels...), conds, sc, nil
		}
		leftCols := map[ColID]bool{}
		for _, r := range lrels {
			for c := range r.cols {
				leftCols[c] = true
			}
		}
		rightCols := map[ColID]bool{}
		for _, r := range rrels {
			for c := range r.cols {
				rightCols[c] = true
			}
		}
		// ON conditions on the right side alone filter the right input.
		var joinConds []Expr
		for _, c := range on {
			used := ColumnsUsed(c)
			if len(used) > 0 && subset(used, rightCols) {
				rconds = append(rconds, c)
			} else {
				joinConds = append(joinConds, c)
			}
		}
		lj := &leftJoin{lrels: lrels, rrels: rrels, lconds: lconds, rconds: rconds, joinConds: joinConds, leftCols: leftCols}
		return []*rel{newLeftJoinRel(lj, rightCols)}, nil, sc, nil
	}
	return nil, nil, nil, fmt.Errorf("unsupported FROM item %T", te)
}

func checkDuplicateAliases(sc *scope) error {
	seen := map[string]ColID{}
	for _, c := range sc.cols {
		if c.hidden {
			continue
		}
		key := c.table + "\x00" + c.name
		if _, ok := seen[key]; ok {
			return fmt.Errorf("table name %q specified more than once", c.table)
		}
		seen[key] = c.id
	}
	return nil
}

func subset(a, b map[ColID]bool) bool {
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func (p *Planner) filter(n Node, conds []Expr) Node {
	if len(conds) == 0 {
		return n
	}
	f := &Filter{Input: n, Pred: AndAll(conds)}
	f.cols = n.Columns()
	f.est = Estimate{Rows: n.Est().Rows * p.selectivity(conds), Cost: n.Est().Cost + n.Est().Rows*cpuOp*float64(len(conds))}
	return f
}

// planRegion chooses access paths, join order and join algorithms for a set
// of inner-joined inputs and the conjuncts over them.
func (p *Planner) planRegion(rels []*rel, conds []Expr) (Node, error) {
	n := len(rels)
	owner := map[ColID]int{}
	for i, r := range rels {
		for c := range r.cols {
			owner[c] = i
		}
	}
	single := make([][]Expr, n)
	var multi []Expr
	var multiMask []uint64
	var constant []Expr
	for _, c := range conds {
		var mask uint64
		for col := range ColumnsUsed(c) {
			mask |= 1 << owner[col]
		}
		switch bits.OnesCount64(mask) {
		case 0:
			constant = append(constant, c)
		case 1:
			i := bits.TrailingZeros64(mask)
			single[i] = append(single[i], c)
		default:
			multi = append(multi, c)
			multiMask = append(multiMask, mask)
		}
	}
	planned := make([]Node, n)
	for i, r := range rels {
		if r.access != nil {
			planned[i] = p.accessPath(*r.access, single[i])
			continue
		}
		if r.node != nil {
			planned[i] = p.filter(r.node, single[i])
			continue
		}
		var pushed, above []Expr
		for _, c := range single[i] {
			if subset(ColumnsUsed(c), r.lj.leftCols) {
				pushed = append(pushed, c)
			} else {
				above = append(above, c)
			}
		}
		node, err := p.planLeftJoin(r.lj, pushed)
		if err != nil {
			return nil, err
		}
		planned[i] = p.filter(node, above)
	}
	if n == 1 {
		return p.filter(planned[0], constant), nil
	}
	if n > 16 {
		return nil, fmt.Errorf("too many tables in one join (%d, max 16)", n)
	}

	type entry struct {
		node Node
	}
	best := make(map[uint64]entry, 1<<min(n, 12))
	for i := range n {
		best[1<<i] = entry{planned[i]}
	}
	condsFor := func(mask, rest uint64, i int) []Expr {
		var out []Expr
		for k, c := range multi {
			m := multiMask[k]
			if m&mask == m && m&rest != m && m&(1<<i) != 0 {
				out = append(out, c)
			}
		}
		return out
	}
	connected := func(rest uint64, i int) bool {
		for _, m := range multiMask {
			if m&(1<<i) != 0 && m&rest != 0 {
				return true
			}
		}
		return false
	}
	extend := func(mask uint64) {
		var bestNode Node
		anyConnected := false
		for i := range n {
			if mask&(1<<i) != 0 && connected(mask&^(1<<i), i) {
				if _, ok := best[mask&^(1<<i)]; ok {
					anyConnected = true
				}
			}
		}
		for i := range n {
			bit := uint64(1) << i
			if mask&bit == 0 {
				continue
			}
			rest := mask &^ bit
			left, ok := best[rest]
			if !ok {
				continue
			}
			// Avoid cross products when a connected join exists.
			if anyConnected && !connected(rest, i) {
				continue
			}
			jc := condsFor(mask, rest, i)
			var cand Node
			if rels[i].access != nil {
				cand = p.joinWithBase(sql.JoinInner, left.node, rels[i], single[i], jc)
			} else {
				cand = p.bestJoin(sql.JoinInner, left.node, planned[i], jc)
			}
			if bestNode == nil || cand.Est().Cost < bestNode.Est().Cost {
				bestNode = cand
			}
		}
		if bestNode != nil {
			best[mask] = entry{bestNode}
		}
	}
	full := uint64(1)<<n - 1
	if n <= 10 {
		// Dynamic programming over subsets, left-deep.
		for size := 2; size <= n; size++ {
			for mask := uint64(1); mask <= full; mask++ {
				if bits.OnesCount64(mask) == size {
					extend(mask)
				}
			}
		}
	} else {
		// Greedy: start from the smallest input, add the cheapest next join.
		start := 0
		for i := range n {
			if planned[i].Est().Rows < planned[start].Est().Rows {
				start = i
			}
		}
		mask := uint64(1) << start
		for mask != full {
			var bestMask uint64
			var bestCost float64
			for i := range n {
				if mask&(1<<i) != 0 {
					continue
				}
				m := mask | 1<<i
				extend(m)
				if e, ok := best[m]; ok && (bestMask == 0 || e.node.Est().Cost < bestCost) {
					bestMask, bestCost = m, e.node.Est().Cost
				}
			}
			mask = bestMask
		}
	}
	root, ok := best[full]
	if !ok {
		return nil, fmt.Errorf("internal: no join order found")
	}
	return p.filter(root.node, constant), nil
}

// ---------------------------------------------------------------------------
// Joins
// ---------------------------------------------------------------------------

// equiKeys splits join conditions into equality key pairs (left expression,
// right expression, original condition) and the rest.
func equiKeys(conds []Expr, leftCols, rightCols map[ColID]bool) (lk, rk, orig, rest []Expr) {
	for _, c := range conds {
		if b, ok := c.(*Binary); ok && b.Op == "=" {
			lu, ru := ColumnsUsed(b.L), ColumnsUsed(b.R)
			switch {
			case len(lu) > 0 && len(ru) > 0 && subset(lu, leftCols) && subset(ru, rightCols):
				lk, rk, orig = append(lk, b.L), append(rk, b.R), append(orig, c)
				continue
			case len(lu) > 0 && len(ru) > 0 && subset(ru, leftCols) && subset(lu, rightCols):
				lk, rk, orig = append(lk, b.R), append(rk, b.L), append(orig, c)
				continue
			}
		}
		rest = append(rest, c)
	}
	return lk, rk, orig, rest
}

func colSet(cols []ColID) map[ColID]bool {
	m := make(map[ColID]bool, len(cols))
	for _, c := range cols {
		m[c] = true
	}
	return m
}

func (p *Planner) joinRows(kind sql.JoinKind, l, r Node, conds []Expr) float64 {
	rows := l.Est().Rows * r.Est().Rows * p.selectivity(conds)
	switch kind {
	case sql.JoinLeft:
		rows = math.Max(rows, l.Est().Rows)
	case sql.JoinSemi:
		rows = math.Min(rows, l.Est().Rows)
	case sql.JoinAnti:
		rows = math.Max(l.Est().Rows-math.Min(rows, l.Est().Rows), l.Est().Rows*0.1)
	}
	return rows
}

// joinCols is a join's output: both sides, or the left alone for semi and
// anti joins.
func joinCols(kind sql.JoinKind, left []ColID, right []ColID) []ColID {
	if kind == sql.JoinSemi || kind == sql.JoinAnti {
		return append([]ColID{}, left...)
	}
	return append(append([]ColID{}, left...), right...)
}

// bestJoin picks between hash join and nested-loop join for two planned
// inputs.
func (p *Planner) bestJoin(kind sql.JoinKind, left, right Node, conds []Expr) Node {
	cols := joinCols(kind, left.Columns(), right.Columns())
	rows := p.joinRows(kind, left, right, conds)
	if kind == sql.JoinInner && len(conds) == 0 {
		kind = sql.JoinCross
	}
	lk, rk, _, rest := equiKeys(conds, colSet(left.Columns()), colSet(right.Columns()))
	le, re := left.Est(), right.Est()
	nl := &NestedLoopJoin{Kind: kind, Left: left, Right: right, Cond: AndAll(conds)}
	nl.cols = cols
	nl.est = Estimate{Rows: rows, Cost: le.Cost + re.Cost + le.Rows*re.Rows*cpuOp + rows*cpuRow}
	if len(lk) == 0 {
		return nl
	}
	hj := &HashJoin{Kind: kind, Left: left, Right: right, LeftKeys: lk, RightKeys: rk, Residual: AndAll(rest)}
	hj.cols = cols
	hj.est = Estimate{Rows: rows, Cost: le.Cost + re.Cost + (le.Rows+re.Rows*2)*cpuRow + rows*cpuRow}
	if hj.est.Cost <= nl.est.Cost {
		return hj
	}
	return nl
}

// joinWithBase joins a planned left input with a base table on the right,
// considering index nested-loop joins through the table's indexes as well as
// hash and nested-loop joins over the table's best standalone access path.
func (p *Planner) joinWithBase(kind sql.JoinKind, left Node, r *rel, rightFilters, conds []Expr) Node {
	right := p.accessPath(*r.access, rightFilters)
	best := p.bestJoin(kind, left, right, conds)
	leftCols := colSet(left.Columns())
	lk, rk, orig, _ := equiKeys(conds, leftCols, r.cols)
	if len(lk) == 0 {
		return best
	}
	acc := *r.access
	t := acc.Table
	tableRows := p.tableRows(t)
	// Map right-side columns (by table column index) to left key expressions.
	keyFor := map[int]Expr{}
	keyCond := map[int]Expr{}
	for i, re := range rk {
		if c, ok := re.(*ColRef); ok {
			if o, ok := p.origin[c.ID]; ok && o.table == t {
				col := o.col
				if col == -1 && t.RowIDCol >= 0 {
					col = t.RowIDCol
				}
				if _, dup := keyFor[col]; !dup {
					keyFor[col] = lk[i]
					keyCond[col] = orig[i]
				}
			}
		}
	}
	consider := func(ix *catalog.Index, keys []Expr, used []Expr, matchesPerKey, probeCost float64) {
		var residual []Expr
		for _, c := range conds {
			if !slices.Contains(used, c) {
				residual = append(residual, c)
			}
		}
		// The key equalities are enforced by the lookup itself: encoded keys
		// are equal exactly when the values compare equal.
		ij := &IndexJoin{Kind: kind, Left: left, Right: acc, Index: ix, Keys: keys,
			RightFilter: AndAll(rightFilters), Residual: AndAll(residual)}
		ij.cols = joinCols(kind, left.Columns(), acc.Cols)
		le := left.Est()
		rows := p.joinRows(kind, left, right, conds)
		ij.est = Estimate{Rows: rows, Cost: le.Cost + le.Rows*(probeCost+matchesPerKey*cpuRow) + rows*cpuRow}
		if ij.est.Cost < best.Est().Cost {
			best = ij
		}
	}
	// Rowid tree.
	rowidCol := -1
	if t.RowIDCol >= 0 {
		rowidCol = t.RowIDCol
	}
	if k, ok := keyFor[rowidCol]; ok {
		consider(nil, []Expr{k}, []Expr{keyCond[rowidCol]}, 1, probeCostPK)
	}
	for _, ix := range p.Cat.TableIndexes(t.Name) {
		var keys, used []Expr
		for _, col := range ix.Columns {
			k, ok := keyFor[col]
			if !ok {
				break
			}
			keys = append(keys, k)
			used = append(used, keyCond[col])
		}
		if len(keys) == 0 {
			continue
		}
		matches := 1.0
		if !ix.Unique || len(keys) != len(ix.Columns) {
			matches = math.Max(1, tableRows/p.ndvOf(t, ix.Columns[0]))
			for _, col := range ix.Columns[1:len(keys)] {
				matches = math.Max(1, matches/p.ndvOf(t, col))
			}
		}
		consider(ix, keys, used, matches, probeCostIndex+matches*fetchCost)
	}
	return best
}
