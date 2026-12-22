package exec

import (
	"github.com/mananbatraa/sql-query-engine/internal/plan"
	"github.com/mananbatraa/sql-query-engine/internal/sql"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// AttachSubqueries prepares the SubPlans of a plan for one execution in ctx.
// The caller runs release when done, so that a plan kept for reuse does not
// hold on to the transaction and the rows of its last run.
func AttachSubqueries(ctx *Ctx, subs []*plan.SubPlan) (release func()) {
	for _, sp := range subs {
		attachSubquery(ctx, sp)
	}
	return func() {
		for _, sp := range subs {
			sp.Run = nil
		}
	}
}

// attachSubquery gives a SubPlan a runner that executes it in ctx. The
// SubPlan's iterator tree is built once and re-opened for every run, so
// EXPLAIN ANALYZE reports its loops.
func attachSubquery(ctx *Ctx, sp *plan.SubPlan) {
	var it Iterator
	sp.Run = func(root plan.Node) (plan.RowIter, error) {
		if it == nil {
			var err error
			if it, err = Build(ctx, root); err != nil {
				return nil, err
			}
		}
		if err := it.Open(); err != nil {
			_ = it.Close()
			return nil, err
		}
		return it, nil
	}
}

// setOpIter implements UNION [ALL], INTERSECT and EXCEPT. UNION ALL streams
// both inputs; the others keep a hash set of encoded rows. INTERSECT and
// EXCEPT build the set from the right input first, then stream the left.
type setOpIter struct {
	op          sql.SetOp
	left, right Iterator

	onRight bool
	seen    map[string]bool // rows already emitted
	other   map[string]bool // INTERSECT / EXCEPT: rows of the right input
}

func (s *setOpIter) Open() error {
	s.onRight, s.seen, s.other = false, nil, nil
	if s.op != sql.UnionAll {
		s.seen = map[string]bool{}
	}
	if s.op == sql.Intersect || s.op == sql.Except {
		s.other = map[string]bool{}
		rows, err := Run(s.right)
		if err != nil {
			return err
		}
		for _, r := range rows {
			s.other[string(types.EncodeKeyRow(nil, r...))] = true
		}
	}
	return s.left.Open()
}

func (s *setOpIter) Next() (types.Row, error) {
	for {
		in := s.left
		if s.onRight {
			in = s.right
		}
		r, err := in.Next()
		if err != nil {
			return nil, err
		}
		if r == nil {
			if s.onRight || s.other != nil {
				return nil, nil
			}
			// UNION: switch to the right input.
			if err := s.left.Close(); err != nil {
				return nil, err
			}
			if err := s.right.Open(); err != nil {
				return nil, err
			}
			s.onRight = true
			continue
		}
		if s.seen == nil {
			return r, nil
		}
		k := string(types.EncodeKeyRow(nil, r...))
		if s.seen[k] {
			continue
		}
		switch s.op {
		case sql.Intersect:
			if !s.other[k] {
				continue
			}
		case sql.Except:
			if s.other[k] {
				continue
			}
		}
		s.seen[k] = true
		return r, nil
	}
}

func (s *setOpIter) Close() error {
	s.seen, s.other = nil, nil
	if s.onRight {
		return s.right.Close()
	}
	return s.left.Close()
}
