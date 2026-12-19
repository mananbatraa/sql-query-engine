// Package types defines the SQL value model: the runtime Value, column types,
// three-valued comparison, arithmetic, and the binary encodings used for rows
// and for order-preserving index keys.
package types

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Kind is the runtime type tag of a Value.
type Kind uint8

// Value kinds. The numeric order doubles as the cross-type sort order used by
// ORDER BY and index keys: NULL < BOOLEAN < numbers < TEXT.
const (
	KindNull Kind = iota
	KindBool
	KindInt
	KindFloat
	KindText
)

func (k Kind) String() string {
	switch k {
	case KindNull:
		return "NULL"
	case KindBool:
		return "BOOLEAN"
	case KindInt:
		return "INTEGER"
	case KindFloat:
		return "REAL"
	case KindText:
		return "TEXT"
	}
	return fmt.Sprintf("Kind(%d)", uint8(k))
}

// Type is a declared column type.
type Type uint8

// Declared column types.
const (
	TypeAny Type = iota // only used internally for expressions of unknown type
	TypeInt
	TypeFloat
	TypeText
	TypeBool
)

func (t Type) String() string {
	switch t {
	case TypeInt:
		return "INTEGER"
	case TypeFloat:
		return "REAL"
	case TypeText:
		return "TEXT"
	case TypeBool:
		return "BOOLEAN"
	}
	return "ANY"
}

// ParseType maps a SQL type name (and common aliases) to a Type.
func ParseType(name string) (Type, error) {
	switch strings.ToUpper(name) {
	case "INT", "INTEGER", "BIGINT", "SMALLINT":
		return TypeInt, nil
	case "REAL", "FLOAT", "DOUBLE", "NUMERIC", "DECIMAL":
		return TypeFloat, nil
	case "TEXT", "VARCHAR", "CHAR", "STRING":
		return TypeText, nil
	case "BOOL", "BOOLEAN":
		return TypeBool, nil
	}
	return TypeAny, fmt.Errorf("unknown type %q", name)
}

// Value is a single SQL value. The zero Value is NULL.
type Value struct {
	K Kind
	I int64 // KindInt, KindBool (0/1)
	F float64
	S string
}

// Constructors.
var Null = Value{}

func Int(i int64) Value     { return Value{K: KindInt, I: i} }
func Float(f float64) Value { return Value{K: KindFloat, F: f} }
func Text(s string) Value   { return Value{K: KindText, S: s} }
func Bool(b bool) Value {
	if b {
		return Value{K: KindBool, I: 1}
	}
	return Value{K: KindBool}
}

// IsNull reports whether v is SQL NULL.
func (v Value) IsNull() bool { return v.K == KindNull }

// IsNumeric reports whether v is an INTEGER or REAL.
func (v Value) IsNumeric() bool { return v.K == KindInt || v.K == KindFloat }

// AsFloat returns the numeric value as float64.
func (v Value) AsFloat() float64 {
	if v.K == KindInt {
		return float64(v.I)
	}
	return v.F
}

// Truthy reports whether v counts as TRUE in a WHERE clause. NULL is not true.
func (v Value) Truthy() bool {
	switch v.K {
	case KindBool, KindInt:
		return v.I != 0
	case KindFloat:
		return v.F != 0
	}
	return false
}

// String renders v the way the REPL and the logic tests print it.
func (v Value) String() string {
	switch v.K {
	case KindNull:
		return "NULL"
	case KindBool:
		if v.I != 0 {
			return "true"
		}
		return "false"
	case KindInt:
		return strconv.FormatInt(v.I, 10)
	case KindFloat:
		return FormatFloat(v.F)
	case KindText:
		return v.S
	}
	return "?"
}

// SQLLiteral renders v as a SQL literal that parses back to the same value.
func (v Value) SQLLiteral() string {
	switch v.K {
	case KindText:
		return "'" + strings.ReplaceAll(v.S, "'", "''") + "'"
	case KindBool:
		if v.I != 0 {
			return "TRUE"
		}
		return "FALSE"
	case KindFloat:
		s := FormatFloat(v.F)
		if !strings.ContainsAny(s, ".eEIN") {
			s += ".0"
		}
		return s
	}
	return v.String()
}

// FormatFloat formats a float compactly (shortest repr that round-trips).
func FormatFloat(f float64) string {
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// Compare orders two non-NULL values. Integers and reals compare numerically;
// otherwise values of different kinds order by kind. NULLs sort first.
func Compare(a, b Value) int {
	if a.K == KindNull || b.K == KindNull {
		return cmpInt(nonNull(a), nonNull(b))
	}
	if a.IsNumeric() && b.IsNumeric() {
		if a.K == KindInt && b.K == KindInt {
			return cmpInt(a.I, b.I)
		}
		return cmpFloat(a.AsFloat(), b.AsFloat())
	}
	if a.K != b.K {
		return cmpInt(int64(a.K), int64(b.K))
	}
	switch a.K {
	case KindBool:
		return cmpInt(a.I, b.I)
	case KindText:
		return strings.Compare(a.S, b.S)
	}
	return 0
}

func nonNull(v Value) int64 {
	if v.K == KindNull {
		return 0
	}
	return 1
}

func cmpInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	case a == b:
		return 0
	}
	// NaN handling: NaN sorts before every other number and equals itself.
	switch {
	case math.IsNaN(a) && math.IsNaN(b):
		return 0
	case math.IsNaN(a):
		return -1
	}
	return 1
}

// Equal reports SQL-ish equality for grouping/DISTINCT: NULLs are equal to each
// other (as in GROUP BY), numbers compare numerically.
func Equal(a, b Value) bool { return Compare(a, b) == 0 }

// Errors returned by value operations.
var (
	ErrDivByZero = errors.New("division by zero")
	ErrOverflow  = errors.New("integer out of range")
)

// Coerce converts v to the declared column type t, as INSERT and UPDATE do.
// NULL stays NULL. Lossy conversions (e.g. 2.5 into INTEGER) are errors.
func Coerce(v Value, t Type) (Value, error) {
	if v.K == KindNull || t == TypeAny {
		return v, nil
	}
	switch t {
	case TypeInt:
		switch v.K {
		case KindInt:
			return v, nil
		case KindFloat:
			if v.F == math.Trunc(v.F) && v.F >= -9.223372036854775e18 && v.F < 9.223372036854775e18 {
				return Int(int64(v.F)), nil
			}
		case KindText:
			if i, err := strconv.ParseInt(strings.TrimSpace(v.S), 10, 64); err == nil {
				return Int(i), nil
			}
		case KindBool:
			return Int(v.I), nil
		}
	case TypeFloat:
		switch v.K {
		case KindInt:
			return Float(float64(v.I)), nil
		case KindFloat:
			return v, nil
		case KindText:
			if f, err := strconv.ParseFloat(strings.TrimSpace(v.S), 64); err == nil {
				return Float(f), nil
			}
		}
	case TypeText:
		if v.K == KindText {
			return v, nil
		}
		return Text(v.String()), nil
	case TypeBool:
		switch v.K {
		case KindBool:
			return v, nil
		case KindInt:
			if v.I == 0 || v.I == 1 {
				return Bool(v.I == 1), nil
			}
		case KindText:
			switch strings.ToLower(strings.TrimSpace(v.S)) {
			case "true", "t", "1":
				return Bool(true), nil
			case "false", "f", "0":
				return Bool(false), nil
			}
		}
	}
	return Null, fmt.Errorf("cannot convert %s %s to %s", v.K, v.SQLLiteral(), t)
}

// Arith applies a binary arithmetic operator (+ - * / %). NULL operands give NULL.
func Arith(op byte, a, b Value) (Value, error) {
	if a.K == KindNull || b.K == KindNull {
		return Null, nil
	}
	if !a.IsNumeric() || !b.IsNumeric() {
		return Null, fmt.Errorf("operator %c needs numbers, got %s and %s", op, a.K, b.K)
	}
	if a.K == KindInt && b.K == KindInt {
		x, y := a.I, b.I
		switch op {
		case '+':
			r := x + y
			if (r > x) != (y > 0) {
				return Null, ErrOverflow
			}
			return Int(r), nil
		case '-':
			r := x - y
			if (r < x) != (y > 0) {
				return Null, ErrOverflow
			}
			return Int(r), nil
		case '*':
			if x == 0 || y == 0 {
				return Int(0), nil
			}
			r := x * y
			if r/y != x || (x == -1 && y == math.MinInt64) || (y == -1 && x == math.MinInt64) {
				return Null, ErrOverflow
			}
			return Int(r), nil
		case '/':
			if y == 0 {
				return Null, ErrDivByZero
			}
			if x == math.MinInt64 && y == -1 {
				return Null, ErrOverflow
			}
			return Int(x / y), nil
		case '%':
			if y == 0 {
				return Null, ErrDivByZero
			}
			if y == -1 {
				return Int(0), nil
			}
			return Int(x % y), nil
		}
		return Null, fmt.Errorf("unknown operator %c", op)
	}
	x, y := a.AsFloat(), b.AsFloat()
	switch op {
	case '+':
		return Float(x + y), nil
	case '-':
		return Float(x - y), nil
	case '*':
		return Float(x * y), nil
	case '/':
		if y == 0 {
			return Null, ErrDivByZero
		}
		return Float(x / y), nil
	case '%':
		if y == 0 {
			return Null, ErrDivByZero
		}
		return Float(math.Mod(x, y)), nil
	}
	return Null, fmt.Errorf("unknown operator %c", op)
}

// Negate returns -v.
func Negate(v Value) (Value, error) {
	switch v.K {
	case KindNull:
		return Null, nil
	case KindInt:
		if v.I == math.MinInt64 {
			return Null, ErrOverflow
		}
		return Int(-v.I), nil
	case KindFloat:
		return Float(-v.F), nil
	}
	return Null, fmt.Errorf("cannot negate %s", v.K)
}
