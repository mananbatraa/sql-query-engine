package exec

import (
	"fmt"

	"github.com/mananbatraa/sql-query-engine/internal/plan"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

type aggState struct {
	count    int64
	sumI     int64
	sumF     float64
	isFloat  bool
	overflow bool // integer SUM overflowed: continue in float
	best     types.Value
	seen     map[string]bool // DISTINCT
}

type aggregator struct {
	fn       string
	arg      plan.Evaluator // nil for COUNT(*)
	distinct bool
}

func (a *aggregator) add(st *aggState, r types.Row) error {
	if a.arg == nil {
		st.count++
		return nil
	}
	v, err := a.arg(r)
	if err != nil {
		return err
	}
	if v.IsNull() {
		return nil
	}
	if a.distinct {
		if st.seen == nil {
			st.seen = map[string]bool{}
		}
		k := string(types.EncodeKey(nil, v))
		if st.seen[k] {
			return nil
		}
		st.seen[k] = true
	}
	st.count++
	switch a.fn {
	case "SUM", "AVG":
		switch v.K {
		case types.KindInt:
			if !st.isFloat && !st.overflow {
				s, err := types.Arith('+', types.Int(st.sumI), v)
				if err == nil {
					st.sumI = s.I
					st.sumF += float64(v.I)
					return nil
				}
				st.overflow = true
			}
			st.sumF += float64(v.I)
		case types.KindFloat:
			st.isFloat = true
			st.sumF += v.F
		default:
			return fmt.Errorf("%s needs numbers, got %s", a.fn, v.K)
		}
	case "MIN":
		if st.count == 1 || types.Compare(v, st.best) < 0 {
			st.best = v
		}
	case "MAX":
		if st.count == 1 || types.Compare(v, st.best) > 0 {
			st.best = v
		}
	}
	return nil
}

func (a *aggregator) result(st *aggState) (types.Value, error) {
	switch a.fn {
	case "COUNT":
		return types.Int(st.count), nil
	case "SUM":
		if st.count == 0 {
			return types.Null, nil
		}
		if st.isFloat {
			return types.Float(st.sumF), nil
		}
		if st.overflow {
			return types.Null, types.ErrOverflow
		}
		return types.Int(st.sumI), nil
	case "AVG":
		if st.count == 0 {
			return types.Null, nil
		}
		return types.Float(st.sumF / float64(st.count)), nil
	case "MIN", "MAX":
		if st.count == 0 {
			return types.Null, nil
		}
		return st.best, nil
	}
	return types.Null, fmt.Errorf("unknown aggregate %s", a.fn)
}

type group struct {
	keys   types.Row
	states []aggState
}

// hashAgg groups its input in a hash table keyed by the encoded group values.
// Groups are emitted in first-seen order.
type hashAgg struct {
	in     Iterator
	group  []plan.Evaluator
	aggs   []*aggregator
	groups []*group
	i      int
}

func buildAggregate(ctx *Ctx, n *plan.HashAggregate) (Iterator, error) {
	in, err := Build(ctx, n.Input)
	if err != nil {
		return nil, err
	}
	l := plan.LayoutOf(n.Input.Columns())
	h := &hashAgg{in: in}
	for _, g := range n.GroupBy {
		ev, err := plan.Compile(g, l)
		if err != nil {
			return nil, err
		}
		h.group = append(h.group, ev)
	}
	for _, a := range n.Aggs {
		ag := &aggregator{fn: a.Fn, distinct: a.Distinct}
		if a.Arg != nil {
			if ag.arg, err = plan.Compile(a.Arg, l); err != nil {
				return nil, err
			}
		}
		h.aggs = append(h.aggs, ag)
	}
	return h, nil
}

func (h *hashAgg) Open() error {
	h.groups, h.i = nil, 0
	if err := h.in.Open(); err != nil {
		return err
	}
	index := map[string]*group{}
	var kb []byte // reused key buffer
	for {
		r, err := h.in.Next()
		if err != nil {
			return err
		}
		if r == nil {
			break
		}
		keys := make(types.Row, len(h.group))
		kb = kb[:0]
		for i, g := range h.group {
			if keys[i], err = g(r); err != nil {
				return err
			}
			kb = types.EncodeKey(kb, keys[i])
		}
		g := index[string(kb)] // no allocation for the lookup
		if g == nil {
			g = &group{keys: keys, states: make([]aggState, len(h.aggs))}
			index[string(kb)] = g
			h.groups = append(h.groups, g)
		}
		for i, a := range h.aggs {
			if err := a.add(&g.states[i], r); err != nil {
				return err
			}
		}
	}
	// No GROUP BY: aggregates over an empty input still return one row.
	if len(h.group) == 0 && len(h.groups) == 0 {
		h.groups = append(h.groups, &group{states: make([]aggState, len(h.aggs))})
	}
	return nil
}

func (h *hashAgg) Next() (types.Row, error) {
	if h.i >= len(h.groups) {
		return nil, nil
	}
	g := h.groups[h.i]
	h.i++
	out := make(types.Row, 0, len(g.keys)+len(h.aggs))
	out = append(out, g.keys...)
	for i, a := range h.aggs {
		v, err := a.result(&g.states[i])
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (h *hashAgg) Close() error { h.groups = nil; return h.in.Close() }
