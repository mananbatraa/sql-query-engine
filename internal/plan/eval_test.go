package plan

import (
	"testing"

	"github.com/mananbatraa/sql-query-engine/internal/types"
)

func TestMatchLike(t *testing.T) {
	cases := []struct {
		s, p string
		want bool
	}{
		{"hello", "hello", true},
		{"hello", "h%", true},
		{"hello", "%llo", true},
		{"hello", "h_l%o", true},
		{"hello", "%l%l%", true},
		{"hello", "h_lo", false},
		{"", "%", true},
		{"", "_", false},
		{"abc", "a%c%", true},
		{"aXbXc", "a%b%d", false},
		{"héllo", "h_llo", true},
		{"mississippi", "%iss%ppi", true},
	}
	for _, c := range cases {
		if got := MatchLike(c.s, c.p); got != c.want {
			t.Errorf("%q LIKE %q = %v", c.s, c.p, got)
		}
	}
}

func TestThreeValuedLogic(t *testing.T) {
	T, F, N := &Const{types.Bool(true)}, &Const{types.Bool(false)}, &Const{types.Null}
	cases := []struct {
		e    Expr
		want types.Value
	}{
		{&Binary{"AND", N, F}, types.Bool(false)},
		{&Binary{"AND", N, T}, types.Null},
		{&Binary{"OR", N, T}, types.Bool(true)},
		{&Binary{"OR", N, F}, types.Null},
		{&Unary{"NOT", N}, types.Null},
		{&Binary{"=", N, N}, types.Null},
		{&In{X: &Const{types.Int(1)}, List: []Expr{&Const{types.Int(2)}, N}}, types.Null},
		{&In{X: &Const{types.Int(1)}, List: []Expr{&Const{types.Int(1)}, N}}, types.Bool(true)},
		{&IsNull{X: N}, types.Bool(true)},
	}
	for _, c := range cases {
		got, err := EvalConstant(c.e)
		if err != nil || got.K != c.want.K || types.Compare(got, c.want) != 0 {
			t.Errorf("%s = %v (%v), want %v", c.e, got, err, c.want)
		}
	}
}
