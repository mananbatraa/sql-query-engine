package types

import (
	"bytes"
	"errors"
	"math"
	"math/rand/v2"
	"testing"
)

func sign(x int) int {
	switch {
	case x < 0:
		return -1
	case x > 0:
		return 1
	}
	return 0
}

func randomValue(r *rand.Rand) Value {
	switch r.IntN(6) {
	case 0:
		return Null
	case 1:
		return Bool(r.IntN(2) == 0)
	case 2:
		return Int(r.Int64N(2000) - 1000)
	case 3:
		return Int(int64(r.Uint64()))
	case 4:
		return Float(r.NormFloat64() * 1000)
	}
	b := make([]byte, r.IntN(6))
	for i := range b {
		b[i] = byte(r.IntN(4)) // includes 0x00 bytes to exercise escaping
	}
	return Text(string(b))
}

// Key encoding must sort exactly like Compare, and round-trip.
func TestKeyEncodingOrder(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		a, b := randomValue(r), randomValue(r)
		ka, kb := EncodeKey(nil, a), EncodeKey(nil, b)
		if got, want := sign(bytes.Compare(ka, kb)), sign(Compare(a, b)); got != want {
			t.Fatalf("order mismatch %v vs %v: keys %d, values %d", a, b, got, want)
		}
		d, rest, err := DecodeKey(append(ka, 0x7f))
		if err != nil || len(rest) != 1 || Compare(d, a) != 0 {
			t.Fatalf("decode %v: %v %v %v", a, d, rest, err)
		}
	}
}

func TestKeyEncodingEdgeCases(t *testing.T) {
	vals := []Value{Float(-1e300), Int(math.MinInt64), Int(-1), Float(-0.5), Int(0), Float(0.25), Int(1),
		Int(1 << 53), Int(1<<53 + 1), Int(math.MaxInt64), Float(1e19), Float(math.Inf(1))}
	for i := 1; i < len(vals); i++ {
		if bytes.Compare(EncodeKey(nil, vals[i-1]), EncodeKey(nil, vals[i])) >= 0 {
			t.Errorf("%v should sort before %v", vals[i-1], vals[i])
		}
	}
	if !bytes.Equal(EncodeKey(nil, Int(3)), EncodeKey(nil, Float(3))) {
		t.Error("3 and 3.0 must encode equally")
	}
	if !bytes.Equal(EncodeKey(nil, Float(0)), EncodeKey(nil, Float(math.Copysign(0, -1)))) {
		t.Error("0 and -0 must encode equally")
	}
}

func TestRowRoundTrip(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	for range 2000 {
		row := make(Row, r.IntN(8))
		for i := range row {
			row[i] = randomValue(r)
		}
		got, err := DecodeRow(EncodeRow(nil, row))
		if err != nil || len(got) != len(row) {
			t.Fatalf("decode: %v", err)
		}
		for i := range row {
			if got[i].K != row[i].K || Compare(got[i], row[i]) != 0 {
				t.Fatalf("value %d: %v != %v", i, got[i], row[i])
			}
		}
	}
	if _, err := DecodeRow([]byte{3, 2}); err == nil {
		t.Fatal("truncated row decoded")
	}
}

func TestArith(t *testing.T) {
	cases := []struct {
		op   byte
		a, b Value
		want Value
		err  error
	}{
		{'+', Int(2), Int(3), Int(5), nil},
		{'/', Int(7), Int(2), Int(3), nil},
		{'/', Float(7), Int(2), Float(3.5), nil},
		{'%', Int(-7), Int(3), Int(-1), nil},
		{'*', Int(math.MaxInt64), Int(2), Null, ErrOverflow},
		{'-', Int(math.MinInt64), Int(1), Null, ErrOverflow},
		{'/', Int(1), Int(0), Null, ErrDivByZero},
		{'/', Int(math.MinInt64), Int(-1), Null, ErrOverflow},
		{'+', Null, Int(1), Null, nil},
	}
	for _, c := range cases {
		got, err := Arith(c.op, c.a, c.b)
		if !errors.Is(err, c.err) || (err == nil && (got.K != c.want.K || Compare(got, c.want) != 0)) {
			t.Errorf("%v %c %v = %v, %v; want %v, %v", c.a, c.op, c.b, got, err, c.want, c.err)
		}
	}
}

func TestCoerce(t *testing.T) {
	ok := []struct {
		v    Value
		t    Type
		want Value
	}{
		{Text("42"), TypeInt, Int(42)},
		{Float(3), TypeInt, Int(3)},
		{Int(3), TypeFloat, Float(3)},
		{Int(1), TypeBool, Bool(true)},
		{Float(2.5), TypeText, Text("2.5")},
		{Null, TypeInt, Null},
	}
	for _, c := range ok {
		got, err := Coerce(c.v, c.t)
		if err != nil || got.K != c.want.K || Compare(got, c.want) != 0 {
			t.Errorf("Coerce(%v, %s) = %v, %v", c.v, c.t, got, err)
		}
	}
	for _, c := range []struct {
		v Value
		t Type
	}{{Float(2.5), TypeInt}, {Text("x"), TypeFloat}, {Int(7), TypeBool}} {
		if _, err := Coerce(c.v, c.t); err == nil {
			t.Errorf("Coerce(%v, %s) should fail", c.v, c.t)
		}
	}
}

func FuzzDecodeRow(f *testing.F) {
	f.Add(EncodeRow(nil, Row{Int(1), Text("x"), Null, Float(2), Bool(true)}))
	f.Fuzz(func(t *testing.T, b []byte) {
		r, err := DecodeRow(b)
		if err != nil {
			return
		}
		if !bytes.Equal(EncodeRow(nil, r), b) {
			// Non-canonical varints may decode; re-encoding must still decode equal.
			r2, err := DecodeRow(EncodeRow(nil, r))
			if err != nil || len(r2) != len(r) {
				t.Fatalf("re-encode failed")
			}
		}
	})
}
