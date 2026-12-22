// Package exec runs physical plans with Volcano-style iterators: every
// operator implements Open/Next/Close and pulls rows from its children one at
// a time.
package exec

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/mananbatraa/sql-query-engine/internal/btree"
	"github.com/mananbatraa/sql-query-engine/internal/catalog"
	"github.com/mananbatraa/sql-query-engine/internal/plan"
	"github.com/mananbatraa/sql-query-engine/internal/storage"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// Iterator is the Volcano operator interface. Next returns (nil, nil) at the
// end of the stream.
type Iterator interface {
	Open() error
	Next() (types.Row, error)
	Close() error
}

// NodeStats are per-operator runtime counters collected for EXPLAIN ANALYZE.
type NodeStats struct {
	Rows  int64
	Loops int64
	Time  time.Duration
}

// Ctx carries what operators need at run time.
type Ctx struct {
	Tx *storage.Tx
	// Interrupt, if set, is polled by scans; a non-nil error aborts the query.
	Interrupt func() error
	// Analyze turns on per-node statistics.
	Analyze bool
	Stats   map[plan.Node]*NodeStats
}

// Build instantiates the iterator tree for a plan.
func Build(ctx *Ctx, n plan.Node) (Iterator, error) {
	it, err := build(ctx, n)
	if err != nil {
		return nil, err
	}
	if ctx.Analyze {
		if ctx.Stats == nil {
			ctx.Stats = map[plan.Node]*NodeStats{}
		}
		st := &NodeStats{}
		ctx.Stats[n] = st
		it = &instrumented{Iterator: it, st: st}
	}
	return it, nil
}

func build(ctx *Ctx, n plan.Node) (Iterator, error) {
	switch n := n.(type) {
	case *plan.Values:
		return &valuesIter{}, nil
	case *plan.SeqScan:
		f, err := compileOpt(n.Filter, plan.LayoutOf(n.Columns()))
		if err != nil {
			return nil, err
		}
		return &seqScan{ctx: ctx, table: n.Table, filter: f}, nil
	case *plan.IndexScan:
		f, err := compileOpt(n.Filter, plan.LayoutOf(n.Columns()))
		if err != nil {
			return nil, err
		}
		is := &indexScan{ctx: ctx, node: n, filter: f}
		for _, e := range n.Range.Eq {
			ev, err := plan.Compile(e, plan.Layout{})
			if err != nil {
				return nil, err
			}
			is.eq = append(is.eq, ev)
		}
		if is.lo, err = compileOpt(n.Range.Lo, plan.Layout{}); err != nil {
			return nil, err
		}
		if is.hi, err = compileOpt(n.Range.Hi, plan.Layout{}); err != nil {
			return nil, err
		}
		return is, nil
	case *plan.Filter:
		in, err := Build(ctx, n.Input)
		if err != nil {
			return nil, err
		}
		f, err := plan.Compile(n.Pred, plan.LayoutOf(n.Input.Columns()))
		if err != nil {
			return nil, err
		}
		return &filterIter{in: in, pred: f}, nil
	case *plan.Project:
		in, err := Build(ctx, n.Input)
		if err != nil {
			return nil, err
		}
		l := plan.LayoutOf(n.Input.Columns())
		evs := make([]plan.Evaluator, len(n.Exprs))
		for i, e := range n.Exprs {
			if evs[i], err = plan.Compile(e, l); err != nil {
				return nil, err
			}
		}
		return &projectIter{in: in, exprs: evs}, nil
	case *plan.NestedLoopJoin:
		l, err := Build(ctx, n.Left)
		if err != nil {
			return nil, err
		}
		r, err := Build(ctx, n.Right)
		if err != nil {
			return nil, err
		}
		cond, err := compileOpt(n.Cond, joinedLayout(n.Left.Columns(), n.Right.Columns()))
		if err != nil {
			return nil, err
		}
		return &nlJoin{left: l, right: r, cond: cond, mode: modeOf(n.Kind), rightWidth: len(n.Right.Columns())}, nil
	case *plan.HashJoin:
		return buildHashJoin(ctx, n)
	case *plan.IndexJoin:
		return buildIndexJoin(ctx, n)
	case *plan.HashAggregate:
		return buildAggregate(ctx, n)
	case *plan.Sort:
		in, err := Build(ctx, n.Input)
		if err != nil {
			return nil, err
		}
		l := plan.LayoutOf(n.Input.Columns())
		keys := make([]plan.Evaluator, len(n.Keys))
		desc := make([]bool, len(n.Keys))
		for i, k := range n.Keys {
			if keys[i], err = plan.Compile(k.Expr, l); err != nil {
				return nil, err
			}
			desc[i] = k.Desc
		}
		s := &sortIter{in: in, keys: keys, desc: desc}
		if s.limit, err = compileOpt(n.Limit, plan.Layout{}); err != nil {
			return nil, err
		}
		if s.offset, err = compileOpt(n.Offset, plan.Layout{}); err != nil {
			return nil, err
		}
		return s, nil
	case *plan.Distinct:
		in, err := Build(ctx, n.Input)
		if err != nil {
			return nil, err
		}
		return &distinctIter{in: in}, nil
	case *plan.SetOp:
		l, err := Build(ctx, n.Left)
		if err != nil {
			return nil, err
		}
		r, err := Build(ctx, n.Right)
		if err != nil {
			return nil, err
		}
		return &setOpIter{op: n.Op, left: l, right: r}, nil
	case *plan.Limit:
		in, err := Build(ctx, n.Input)
		if err != nil {
			return nil, err
		}
		l := &limitIter{in: in}
		if l.limitExpr, err = compileOpt(n.Limit, plan.Layout{}); err != nil {
			return nil, err
		}
		if l.offsetExpr, err = compileOpt(n.Offset, plan.Layout{}); err != nil {
			return nil, err
		}
		return l, nil
	}
	return nil, fmt.Errorf("exec: unsupported plan node %T", n)
}

func compileOpt(e plan.Expr, l plan.Layout) (plan.Evaluator, error) {
	if e == nil {
		return nil, nil
	}
	return plan.Compile(e, l)
}

func passes(f plan.Evaluator, r types.Row) (bool, error) {
	if f == nil {
		return true, nil
	}
	v, err := f(r)
	if err != nil {
		return false, err
	}
	return v.Truthy(), nil
}

// Run drains an iterator into a slice.
func Run(it Iterator) ([]types.Row, error) {
	if err := it.Open(); err != nil {
		_ = it.Close()
		return nil, err
	}
	var out []types.Row
	for {
		r, err := it.Next()
		if err != nil {
			_ = it.Close()
			return nil, err
		}
		if r == nil {
			break
		}
		out = append(out, r)
	}
	return out, it.Close()
}

// ---------------------------------------------------------------------------
// Table access helpers (also used by DML in the engine)
// ---------------------------------------------------------------------------

// DecodeTableRow decodes a stored row and appends its rowid, matching the
// column layout of a TableAccess.
func DecodeTableRow(t *catalog.Table, key, val []byte) (types.Row, error) {
	r, err := types.DecodeRowExtra(val, 1)
	if err != nil {
		return nil, err
	}
	id, err := types.DecodeRowIDKey(key)
	if err != nil {
		return nil, err
	}
	// Rows written before ALTER TABLE ADD COLUMN are shorter: fill in the
	// value the column had when it was added (its DEFAULT, or NULL).
	for i := len(r); i < len(t.Columns); i++ {
		r = append(r, t.MissingValue(i))
	}
	return append(r, types.Int(id)), nil
}

// FetchRow reads one row by rowid.
func FetchRow(tx *storage.Tx, t *catalog.Table, rowid int64) (types.Row, bool, error) {
	k := types.RowIDKey(rowid)
	v, ok, err := btree.Open(tx, t.Root).Get(k)
	if err != nil || !ok {
		return nil, false, err
	}
	r, err := DecodeTableRow(t, k, v)
	return r, err == nil, err
}

// IndexKey builds the index entry key for a row: encoded column values
// followed by the rowid.
func IndexKey(ix *catalog.Index, row types.Row, rowid int64) []byte {
	var k []byte
	for _, c := range ix.Columns {
		k = types.EncodeKey(k, row[c])
	}
	return append(k, types.RowIDKey(rowid)...)
}

// IndexPrefix encodes values for a prefix of an index's columns.
func IndexPrefix(vals []types.Value) []byte {
	return types.EncodeKeyRow(nil, vals...)
}

func rowidOfIndexKey(k []byte) (int64, error) {
	if len(k) < 8 {
		return 0, types.ErrCorrupt
	}
	return types.DecodeRowIDKey(k[len(k)-8:])
}

// rowidBound converts a search value for the rowid tree. ok=false means no
// integer can satisfy it (for equality) or the bound is unusable.
func rowidValue(v types.Value, roundUp bool) (int64, bool) {
	switch v.K {
	case types.KindInt:
		return v.I, true
	case types.KindFloat:
		f := math.Floor(v.F)
		if roundUp {
			f = math.Ceil(v.F)
		}
		if math.IsNaN(f) || f < -9.2e18 || f > 9.2e18 {
			return 0, false
		}
		return int64(f), true
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// Scans
// ---------------------------------------------------------------------------

type valuesIter struct{ done bool }

func (v *valuesIter) Open() error { v.done = false; return nil }
func (v *valuesIter) Next() (types.Row, error) {
	if v.done {
		return nil, nil
	}
	v.done = true
	return types.Row{}, nil
}
func (v *valuesIter) Close() error { return nil }

type seqScan struct {
	ctx    *Ctx
	table  *catalog.Table
	filter plan.Evaluator
	cur    *btree.Cursor
	n      int
}

func (s *seqScan) Open() error {
	s.cur = btree.Open(s.ctx.Tx, s.table.Root).First()
	return s.cur.Err()
}

func (s *seqScan) Next() (types.Row, error) {
	for s.cur.Valid() {
		r, err := DecodeTableRow(s.table, s.cur.Key(), s.cur.Value())
		if err != nil {
			return nil, err
		}
		s.cur.Next()
		if s.n++; s.n%1024 == 0 && s.ctx.Interrupt != nil {
			if err := s.ctx.Interrupt(); err != nil {
				return nil, err
			}
		}
		ok, err := passes(s.filter, r)
		if err != nil {
			return nil, err
		}
		if ok {
			return r, nil
		}
	}
	return nil, s.cur.Err()
}

func (s *seqScan) Close() error { return nil }

type indexScan struct {
	ctx    *Ctx
	node   *plan.IndexScan
	filter plan.Evaluator
	eq     []plan.Evaluator // key range bounds, evaluated at Open
	lo, hi plan.Evaluator
	cur    *btree.Cursor
	prefix []byte
	upper  []byte // inclusive upper bound on keys, nil if none
	point  types.Row
	done   bool
	n      int
}

// bounds evaluates the key range. ok=false means a bound is NULL, so no
// row can match.
func (s *indexScan) bounds() (eq []types.Value, lo, hi *types.Value, ok bool, err error) {
	eq = make([]types.Value, len(s.eq))
	for i, ev := range s.eq {
		if eq[i], err = ev(nil); err != nil || eq[i].IsNull() {
			return nil, nil, nil, false, err
		}
	}
	bound := func(ev plan.Evaluator) (*types.Value, bool, error) {
		if ev == nil {
			return nil, true, nil
		}
		v, err := ev(nil)
		if err != nil || v.IsNull() {
			return nil, false, err
		}
		return &v, true, nil
	}
	if lo, ok, err = bound(s.lo); !ok {
		return nil, nil, nil, false, err
	}
	if hi, ok, err = bound(s.hi); !ok {
		return nil, nil, nil, false, err
	}
	return eq, lo, hi, true, nil
}

func (s *indexScan) Open() error {
	n := s.node
	s.done, s.point, s.cur, s.upper, s.prefix = false, nil, nil, nil, nil
	tx := s.ctx.Tx
	t := n.Table
	eq, lo, hi, ok, err := s.bounds()
	if err != nil {
		return err
	}
	if !ok {
		s.done = true
		return nil
	}
	if n.Index == nil {
		// Rowid tree.
		if len(eq) == 1 {
			id, ok := rowidValue(eq[0], false)
			if !ok || (eq[0].K == types.KindFloat && float64(id) != eq[0].F) {
				s.done = true
				return nil
			}
			r, found, err := FetchRow(tx, t, id)
			if err != nil {
				return err
			}
			if !found {
				s.done = true
			}
			s.point = r
			return nil
		}
		start := []byte(nil)
		if lo != nil {
			if lo.IsNumeric() {
				id, ok := rowidValue(*lo, true)
				if ok {
					start = types.RowIDKey(id)
				}
			} else if lo.K == types.KindText {
				s.done = true // numbers sort before text: nothing is >= a string
				return nil
			}
		}
		if hi != nil && hi.IsNumeric() {
			if id, ok := rowidValue(*hi, false); ok {
				s.upper = types.RowIDKey(id)
			}
		}
		s.cur = btree.Open(tx, t.Root).Seek(start)
		return s.cur.Err()
	}
	s.prefix = IndexPrefix(eq)
	start := s.prefix
	if lo != nil {
		start = types.EncodeKey(append([]byte(nil), s.prefix...), *lo)
	}
	if hi != nil {
		s.upper = append(types.EncodeKey(append([]byte(nil), s.prefix...), *hi), 0xFF)
	}
	s.cur = btree.Open(tx, n.Index.Root).Seek(start)
	return s.cur.Err()
}

func (s *indexScan) Next() (types.Row, error) {
	if s.done {
		return nil, nil
	}
	n := s.node
	if s.point != nil {
		s.done = true
		ok, err := passes(s.filter, s.point)
		if err != nil || !ok {
			return nil, err
		}
		return s.point, nil
	}
	for s.cur.Valid() {
		k := s.cur.Key()
		if s.upper != nil && bytes.Compare(k, s.upper) > 0 {
			break
		}
		if n.Index != nil && !bytes.HasPrefix(k, s.prefix) {
			break
		}
		var r types.Row
		var err error
		if n.Index == nil {
			r, err = DecodeTableRow(n.Table, k, s.cur.Value())
		} else {
			var id int64
			if id, err = rowidOfIndexKey(k); err == nil {
				var found bool
				r, found, err = FetchRow(s.ctx.Tx, n.Table, id)
				if err == nil && !found {
					err = fmt.Errorf("index %s points at missing row %d", n.Index.Name, id)
				}
			}
		}
		if err != nil {
			return nil, err
		}
		s.cur.Next()
		if s.n++; s.n%1024 == 0 && s.ctx.Interrupt != nil {
			if err := s.ctx.Interrupt(); err != nil {
				return nil, err
			}
		}
		ok, err := passes(s.filter, r)
		if err != nil {
			return nil, err
		}
		if ok {
			return r, nil
		}
	}
	s.done = true
	return nil, s.cur.Err()
}

func (s *indexScan) Close() error { return nil }

// ---------------------------------------------------------------------------
// Row-at-a-time operators
// ---------------------------------------------------------------------------

type filterIter struct {
	in   Iterator
	pred plan.Evaluator
}

func (f *filterIter) Open() error { return f.in.Open() }
func (f *filterIter) Next() (types.Row, error) {
	for {
		r, err := f.in.Next()
		if err != nil || r == nil {
			return nil, err
		}
		ok, err := passes(f.pred, r)
		if err != nil {
			return nil, err
		}
		if ok {
			return r, nil
		}
	}
}
func (f *filterIter) Close() error { return f.in.Close() }

type projectIter struct {
	in    Iterator
	exprs []plan.Evaluator
}

func (p *projectIter) Open() error { return p.in.Open() }
func (p *projectIter) Next() (types.Row, error) {
	r, err := p.in.Next()
	if err != nil || r == nil {
		return nil, err
	}
	out := make(types.Row, len(p.exprs))
	for i, e := range p.exprs {
		if out[i], err = e(r); err != nil {
			return nil, err
		}
	}
	return out, nil
}
func (p *projectIter) Close() error { return p.in.Close() }

// rowCount evaluates a LIMIT or OFFSET, returning unset if there is none.
func rowCount(ev plan.Evaluator, what string, unset int64) (int64, error) {
	if ev == nil {
		return unset, nil
	}
	v, err := ev(nil)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", what, err)
	}
	return plan.RowCount(v, what)
}

type limitIter struct {
	in                    Iterator
	limitExpr, offsetExpr plan.Evaluator
	limit, offset         int64 // evaluated at Open; limit < 0: none
	seen, emitted         int64
}

func (l *limitIter) Open() error {
	l.seen, l.emitted = 0, 0
	var err error
	if l.limit, err = rowCount(l.limitExpr, "LIMIT", -1); err != nil {
		return err
	}
	if l.offset, err = rowCount(l.offsetExpr, "OFFSET", 0); err != nil {
		return err
	}
	return l.in.Open()
}
func (l *limitIter) Next() (types.Row, error) {
	for {
		if l.limit >= 0 && l.emitted >= l.limit {
			return nil, nil
		}
		r, err := l.in.Next()
		if err != nil || r == nil {
			return nil, err
		}
		l.seen++
		if l.seen <= l.offset {
			continue
		}
		l.emitted++
		return r, nil
	}
}
func (l *limitIter) Close() error { return l.in.Close() }

type distinctIter struct {
	in   Iterator
	seen map[string]bool
}

func (d *distinctIter) Open() error { d.seen = map[string]bool{}; return d.in.Open() }
func (d *distinctIter) Next() (types.Row, error) {
	for {
		r, err := d.in.Next()
		if err != nil || r == nil {
			return nil, err
		}
		k := string(types.EncodeKeyRow(nil, r...))
		if !d.seen[k] {
			d.seen[k] = true
			return r, nil
		}
	}
}
func (d *distinctIter) Close() error { return d.in.Close() }

type sortIter struct {
	in            Iterator
	keys          []plan.Evaluator
	desc          []bool
	limit, offset plan.Evaluator
	topN          int64 // evaluated at Open; < 0: sort everything
	rows          []sortRow
	i             int
}

type sortRow struct {
	keys types.Row
	row  types.Row
	seq  int // input position, so equal keys keep input order (stable)
}

func (s *sortIter) less(a, b sortRow) int {
	for i := range a.keys {
		c := types.Compare(a.keys[i], b.keys[i])
		if s.desc[i] {
			c = -c
		}
		if c != 0 {
			return c
		}
	}
	return a.seq - b.seq
}

// heap helpers: a max-heap on less, so the root is the worst row kept.
func (s *sortIter) up(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if s.less(s.rows[i], s.rows[p]) <= 0 {
			return
		}
		s.rows[i], s.rows[p] = s.rows[p], s.rows[i]
		i = p
	}
}

func (s *sortIter) down(i int) {
	n := len(s.rows)
	for {
		l, big := 2*i+1, i
		if l < n && s.less(s.rows[l], s.rows[big]) > 0 {
			big = l
		}
		if r := l + 1; r < n && s.less(s.rows[r], s.rows[big]) > 0 {
			big = r
		}
		if big == i {
			return
		}
		s.rows[i], s.rows[big] = s.rows[big], s.rows[i]
		i = big
	}
}

func (s *sortIter) Open() error {
	s.rows, s.i = nil, 0
	limit, err := rowCount(s.limit, "LIMIT", -1)
	if err != nil {
		return err
	}
	offset, err := rowCount(s.offset, "OFFSET", 0)
	if err != nil {
		return err
	}
	s.topN = -1
	if limit >= 0 && limit <= math.MaxInt64-offset {
		s.topN = limit + offset
	}
	if err := s.in.Open(); err != nil {
		return err
	}
	seq := 0
	for {
		r, err := s.in.Next()
		if err != nil {
			return err
		}
		if r == nil {
			break
		}
		k := make(types.Row, len(s.keys))
		for i, e := range s.keys {
			if k[i], err = e(r); err != nil {
				return err
			}
		}
		sr := sortRow{k, r, seq}
		seq++
		switch {
		case s.topN < 0:
			s.rows = append(s.rows, sr)
		case int64(len(s.rows)) < s.topN:
			s.rows = append(s.rows, sr)
			s.up(len(s.rows) - 1)
		case s.topN > 0 && s.less(sr, s.rows[0]) < 0:
			s.rows[0] = sr
			s.down(0)
		}
	}
	slices.SortFunc(s.rows, s.less)
	return nil
}

func (s *sortIter) Next() (types.Row, error) {
	if s.i >= len(s.rows) {
		return nil, nil
	}
	s.i++
	return s.rows[s.i-1].row, nil
}
func (s *sortIter) Close() error { s.rows = nil; return s.in.Close() }

type instrumented struct {
	Iterator
	st *NodeStats
}

func (i *instrumented) Open() error {
	start := time.Now()
	err := i.Iterator.Open()
	i.st.Loops++
	i.st.Time += time.Since(start)
	return err
}

func (i *instrumented) Next() (types.Row, error) {
	start := time.Now()
	r, err := i.Iterator.Next()
	i.st.Time += time.Since(start)
	if r != nil {
		i.st.Rows++
	}
	return r, err
}
