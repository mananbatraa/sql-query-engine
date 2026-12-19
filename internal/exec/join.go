package exec

import (
	"bytes"

	"github.com/mananbatraa/sql-query-engine/internal/btree"
	"github.com/mananbatraa/sql-query-engine/internal/plan"
	"github.com/mananbatraa/sql-query-engine/internal/sql"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

func concatRows(l, r types.Row) types.Row {
	out := make(types.Row, 0, len(l)+len(r))
	return append(append(out, l...), r...)
}

func nullRow(n int) types.Row { return make(types.Row, n) }

// joinMode is how a join emits rows for a left row.
type joinMode uint8

const (
	modeInner joinMode = iota // every matching pair
	modeLeft                  // every matching pair, or the left row padded with NULLs
	modeSemi                  // the left row once, if anything matches
	modeAnti                  // the left row, if nothing matches
)

func modeOf(k sql.JoinKind) joinMode {
	switch k {
	case sql.JoinLeft:
		return modeLeft
	case sql.JoinSemi:
		return modeSemi
	case sql.JoinAnti:
		return modeAnti
	}
	return modeInner
}

// joinedLayout is the layout of a left row concatenated with a right row,
// which join conditions are evaluated on (also for semi and anti joins,
// whose output is the left row alone).
func joinedLayout(left, right []plan.ColID) plan.Layout {
	return plan.LayoutOf(append(append([]plan.ColID{}, left...), right...))
}

// onMatch decides what a join does when the current left row l has a
// matching pair out: emit (row to return, or nil) and whether to stop
// scanning matches for l.
func onMatch(mode joinMode, l, out types.Row) (emit types.Row, done bool) {
	switch mode {
	case modeSemi:
		return l, true
	case modeAnti:
		return nil, true
	}
	return out, false
}

// onExhausted is what a join emits for left row l after its last match.
func onExhausted(mode joinMode, l types.Row, matched bool, rightWidth int) types.Row {
	switch {
	case mode == modeLeft && !matched:
		return concatRows(l, nullRow(rightWidth))
	case mode == modeAnti && !matched:
		return l
	}
	return nil
}

// nlJoin is a nested-loop join over a materialized right input.
type nlJoin struct {
	left, right Iterator
	cond        plan.Evaluator
	mode        joinMode
	rightWidth  int

	rightRows []types.Row
	cur       types.Row
	ri        int
	matched   bool
}

func (j *nlJoin) Open() error {
	rows, err := Run(j.right)
	if err != nil {
		return err
	}
	j.rightRows, j.cur = rows, nil
	return j.left.Open()
}

func (j *nlJoin) Next() (types.Row, error) {
	for {
		if j.cur == nil {
			l, err := j.left.Next()
			if err != nil || l == nil {
				return nil, err
			}
			j.cur, j.ri, j.matched = l, 0, false
		}
		for j.ri < len(j.rightRows) {
			out := concatRows(j.cur, j.rightRows[j.ri])
			j.ri++
			ok, err := passes(j.cond, out)
			if err != nil {
				return nil, err
			}
			if ok {
				j.matched = true
				emit, done := onMatch(j.mode, j.cur, out)
				if done {
					j.ri = len(j.rightRows)
				}
				if emit != nil {
					if done {
						j.cur = nil
					}
					return emit, nil
				}
			}
		}
		l := j.cur
		j.cur = nil
		if r := onExhausted(j.mode, l, j.matched, j.rightWidth); r != nil {
			return r, nil
		}
	}
}

func (j *nlJoin) Close() error { j.rightRows = nil; return j.left.Close() }

// hashJoin builds on the right input and probes with the left. Keys are
// hashed through the order-preserving key encoding, so 3 and 3.0 meet.
type hashJoin struct {
	left, right         Iterator
	leftKeys, rightKeys []plan.Evaluator
	residual            plan.Evaluator
	mode                joinMode
	rightWidth          int

	table   map[string][]types.Row
	keyBuf  []byte
	cur     types.Row
	bucket  []types.Row
	bi      int
	matched bool
}

func buildHashJoin(ctx *Ctx, n *plan.HashJoin) (Iterator, error) {
	l, err := Build(ctx, n.Left)
	if err != nil {
		return nil, err
	}
	r, err := Build(ctx, n.Right)
	if err != nil {
		return nil, err
	}
	ll, rl := plan.LayoutOf(n.Left.Columns()), plan.LayoutOf(n.Right.Columns())
	j := &hashJoin{left: l, right: r, mode: modeOf(n.Kind), rightWidth: len(n.Right.Columns())}
	for i := range n.LeftKeys {
		lk, err := plan.Compile(n.LeftKeys[i], ll)
		if err != nil {
			return nil, err
		}
		rk, err := plan.Compile(n.RightKeys[i], rl)
		if err != nil {
			return nil, err
		}
		j.leftKeys, j.rightKeys = append(j.leftKeys, lk), append(j.rightKeys, rk)
	}
	if j.residual, err = compileOpt(n.Residual, joinedLayout(n.Left.Columns(), n.Right.Columns())); err != nil {
		return nil, err
	}
	return j, nil
}

// hashKey encodes key values into buf; ok=false if any is NULL (NULL never
// matches).
func hashKey(buf []byte, keys []plan.Evaluator, r types.Row) ([]byte, bool, error) {
	buf = buf[:0]
	for _, k := range keys {
		v, err := k(r)
		if err != nil {
			return buf, false, err
		}
		if v.IsNull() {
			return buf, false, nil
		}
		buf = types.EncodeKey(buf, v)
	}
	return buf, true, nil
}

func (j *hashJoin) Open() error {
	j.table, j.cur = map[string][]types.Row{}, nil
	if err := j.right.Open(); err != nil {
		return err
	}
	for {
		r, err := j.right.Next()
		if err != nil {
			return err
		}
		if r == nil {
			break
		}
		var ok bool
		var err2 error
		j.keyBuf, ok, err2 = hashKey(j.keyBuf, j.rightKeys, r)
		if err2 != nil {
			return err2
		}
		if ok {
			j.table[string(j.keyBuf)] = append(j.table[string(j.keyBuf)], r)
		}
	}
	if err := j.right.Close(); err != nil {
		return err
	}
	return j.left.Open()
}

func (j *hashJoin) Next() (types.Row, error) {
	for {
		if j.cur == nil {
			l, err := j.left.Next()
			if err != nil || l == nil {
				return nil, err
			}
			var ok bool
			j.keyBuf, ok, err = hashKey(j.keyBuf, j.leftKeys, l)
			if err != nil {
				return nil, err
			}
			j.cur, j.bucket, j.bi, j.matched = l, nil, 0, false
			if ok {
				j.bucket = j.table[string(j.keyBuf)]
			}
		}
		for j.bi < len(j.bucket) {
			out := concatRows(j.cur, j.bucket[j.bi])
			j.bi++
			ok, err := passes(j.residual, out)
			if err != nil {
				return nil, err
			}
			if ok {
				j.matched = true
				emit, done := onMatch(j.mode, j.cur, out)
				if done {
					j.bi = len(j.bucket)
				}
				if emit != nil {
					if done {
						j.cur = nil
					}
					return emit, nil
				}
			}
		}
		l := j.cur
		j.cur = nil
		if r := onExhausted(j.mode, l, j.matched, j.rightWidth); r != nil {
			return r, nil
		}
	}
}

func (j *hashJoin) Close() error { j.table = nil; return j.left.Close() }

// indexJoin probes the right table's index (or rowid tree) once per left row.
type indexJoin struct {
	ctx         *Ctx
	node        *plan.IndexJoin
	left        Iterator
	keys        []plan.Evaluator
	rightFilter plan.Evaluator
	residual    plan.Evaluator
	mode        joinMode

	cur     types.Row
	matches []types.Row
	mi      int
	matched bool
}

func buildIndexJoin(ctx *Ctx, n *plan.IndexJoin) (Iterator, error) {
	l, err := Build(ctx, n.Left)
	if err != nil {
		return nil, err
	}
	j := &indexJoin{ctx: ctx, node: n, left: l, mode: modeOf(n.Kind)}
	ll := plan.LayoutOf(n.Left.Columns())
	for _, k := range n.Keys {
		ev, err := plan.Compile(k, ll)
		if err != nil {
			return nil, err
		}
		j.keys = append(j.keys, ev)
	}
	if j.rightFilter, err = compileOpt(n.RightFilter, plan.LayoutOf(n.Right.Cols)); err != nil {
		return nil, err
	}
	if j.residual, err = compileOpt(n.Residual, joinedLayout(n.Left.Columns(), n.Right.Cols)); err != nil {
		return nil, err
	}
	return j, nil
}

func (j *indexJoin) Open() error { j.cur = nil; return j.left.Open() }

// lookup returns right rows matching the key values (before filters).
func (j *indexJoin) lookup(vals []types.Value) ([]types.Row, error) {
	n := j.node
	tx := j.ctx.Tx
	if n.Index == nil {
		id, ok := rowidValue(vals[0], false)
		if !ok || (vals[0].K == types.KindFloat && float64(id) != vals[0].F) {
			return nil, nil
		}
		r, found, err := FetchRow(tx, n.Right.Table, id)
		if err != nil || !found {
			return nil, err
		}
		return []types.Row{r}, nil
	}
	prefix := IndexPrefix(vals)
	var out []types.Row
	for c := btree.Open(tx, n.Index.Root).Seek(prefix); c.Valid(); c.Next() {
		if !bytes.HasPrefix(c.Key(), prefix) {
			break
		}
		id, err := rowidOfIndexKey(c.Key())
		if err != nil {
			return nil, err
		}
		r, found, err := FetchRow(tx, n.Right.Table, id)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, r)
		}
		if err := c.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (j *indexJoin) Next() (types.Row, error) {
	for {
		if j.cur == nil {
			l, err := j.left.Next()
			if err != nil || l == nil {
				return nil, err
			}
			j.cur, j.matches, j.mi, j.matched = l, nil, 0, false
			vals := make([]types.Value, len(j.keys))
			null := false
			for i, k := range j.keys {
				if vals[i], err = k(l); err != nil {
					return nil, err
				}
				null = null || vals[i].IsNull()
			}
			if !null {
				if j.matches, err = j.lookup(vals); err != nil {
					return nil, err
				}
			}
		}
		for j.mi < len(j.matches) {
			r := j.matches[j.mi]
			j.mi++
			ok, err := passes(j.rightFilter, r)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			out := concatRows(j.cur, r)
			if ok, err = passes(j.residual, out); err != nil {
				return nil, err
			}
			if ok {
				j.matched = true
				emit, done := onMatch(j.mode, j.cur, out)
				if done {
					j.mi = len(j.matches)
				}
				if emit != nil {
					if done {
						j.cur = nil
					}
					return emit, nil
				}
			}
		}
		l := j.cur
		j.cur = nil
		if r := onExhausted(j.mode, l, j.matched, len(j.node.Right.Cols)); r != nil {
			return r, nil
		}
	}
}

func (j *indexJoin) Close() error { return j.left.Close() }
