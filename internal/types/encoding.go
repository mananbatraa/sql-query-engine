package types

import (
	"encoding/binary"
	"errors"
	"math"
)

// Row is a tuple of values.
type Row []Value

// Clone returns a copy of r that does not share its backing array.
func (r Row) Clone() Row {
	out := make(Row, len(r))
	copy(out, r)
	return out
}

// ---------------------------------------------------------------------------
// Row encoding: compact, self-describing, not order preserving.
//
//	row   := uvarint(n) value*n
//	value := tag [payload]
//	NULL: tag 0; BOOL: tag 1 + 1 byte; INT: tag 2 + zigzag varint;
//	REAL: tag 3 + 8 bytes; TEXT: tag 4 + uvarint(len) + bytes
// ---------------------------------------------------------------------------

// ErrCorrupt is returned when encoded data cannot be decoded.
var ErrCorrupt = errors.New("corrupt encoded value")

// EncodeRow appends the encoding of r to dst.
func EncodeRow(dst []byte, r Row) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(r)))
	for _, v := range r {
		dst = append(dst, byte(v.K))
		switch v.K {
		case KindBool:
			dst = append(dst, byte(v.I))
		case KindInt:
			dst = binary.AppendVarint(dst, v.I)
		case KindFloat:
			dst = binary.BigEndian.AppendUint64(dst, math.Float64bits(v.F))
		case KindText:
			dst = binary.AppendUvarint(dst, uint64(len(v.S)))
			dst = append(dst, v.S...)
		}
	}
	return dst
}

// DecodeRow decodes a row produced by EncodeRow.
func DecodeRow(b []byte) (Row, error) { return DecodeRowExtra(b, 0) }

// DecodeRowExtra decodes a row, reserving capacity for extra more values so
// callers can append (e.g. the rowid) without reallocating.
func DecodeRowExtra(b []byte, extra int) (Row, error) {
	n, k := binary.Uvarint(b)
	if k <= 0 || n > uint64(len(b)) {
		return nil, ErrCorrupt
	}
	b = b[k:]
	r := make(Row, n, int(n)+extra)
	for i := range r {
		if len(b) == 0 {
			return nil, ErrCorrupt
		}
		kind := Kind(b[0])
		b = b[1:]
		switch kind {
		case KindNull:
		case KindBool:
			if len(b) < 1 {
				return nil, ErrCorrupt
			}
			r[i] = Bool(b[0] != 0)
			b = b[1:]
		case KindInt:
			v, k := binary.Varint(b)
			if k <= 0 {
				return nil, ErrCorrupt
			}
			r[i] = Int(v)
			b = b[k:]
		case KindFloat:
			if len(b) < 8 {
				return nil, ErrCorrupt
			}
			r[i] = Float(math.Float64frombits(binary.BigEndian.Uint64(b)))
			b = b[8:]
		case KindText:
			l, k := binary.Uvarint(b)
			if k <= 0 || l > uint64(len(b)-k) {
				return nil, ErrCorrupt
			}
			r[i] = Text(string(b[k : k+int(l)]))
			b = b[k+int(l):]
		default:
			return nil, ErrCorrupt
		}
	}
	if len(b) != 0 {
		return nil, ErrCorrupt
	}
	return r, nil
}

// ---------------------------------------------------------------------------
// Key encoding: order preserving, so bytes.Compare on encoded keys matches
// Compare on the values (for values of one column type, plus NULL first).
//
//	NULL: 0x00
//	BOOL: 0x01 b
//	INT and REAL: 0x02 + 8-byte sortable float64 + 8-byte sortable int64 tiebreak
//	TEXT: 0x03 + bytes with 0x00 escaped as 0x00 0xFF, terminated by 0x00 0x01
//
// Integers and reals share one tag and one numeric ordering so that a REAL
// search key can probe an INTEGER index. The float64 part orders numerically;
// the int64 part breaks ties between large integers that round to the same
// float64.
// ---------------------------------------------------------------------------

const (
	keyNull byte = 0x00
	keyBool byte = 0x01
	keyNum  byte = 0x02
	keyText byte = 0x03
)

// EncodeKey appends the order-preserving encoding of v to dst.
func EncodeKey(dst []byte, v Value) []byte {
	switch v.K {
	case KindNull:
		return append(dst, keyNull)
	case KindBool:
		return append(dst, keyBool, byte(v.I))
	case KindInt:
		dst = append(dst, keyNum)
		dst = binary.BigEndian.AppendUint64(dst, sortableFloat(float64(v.I)))
		return binary.BigEndian.AppendUint64(dst, uint64(v.I)^(1<<63))
	case KindFloat:
		dst = append(dst, keyNum)
		dst = binary.BigEndian.AppendUint64(dst, sortableFloat(v.F))
		// Tiebreak so that 3.0 and 3 encode identically: the integer part,
		// clamped. Non-integral floats sit between neighbours via the float part.
		return binary.BigEndian.AppendUint64(dst, uint64(clampInt(v.F))^(1<<63))
	case KindText:
		dst = append(dst, keyText)
		for i := 0; i < len(v.S); i++ {
			c := v.S[i]
			if c == 0 {
				dst = append(dst, 0x00, 0xFF)
				continue
			}
			dst = append(dst, c)
		}
		return append(dst, 0x00, 0x01)
	}
	return dst
}

func clampInt(f float64) int64 {
	switch {
	case math.IsNaN(f):
		return math.MinInt64
	case f >= 9.223372036854775807e18:
		return math.MaxInt64
	case f <= -9.223372036854775808e18:
		return math.MinInt64
	}
	return int64(math.Floor(f))
}

func sortableFloat(f float64) uint64 {
	if f == 0 {
		f = 0 // fold -0 into +0
	}
	if math.IsNaN(f) {
		return 0 // NaN sorts first among numbers
	}
	b := math.Float64bits(f)
	if b&(1<<63) != 0 {
		return ^b
	}
	return b | (1 << 63)
}

// EncodeKeyRow encodes a tuple of values as one composite key.
func EncodeKeyRow(dst []byte, vals ...Value) []byte {
	for _, v := range vals {
		dst = EncodeKey(dst, v)
	}
	return dst
}

// DecodeKey decodes one key value from b and returns the rest. INT and REAL
// keys both decode to the original kind only when the value is integral and
// was stored from an INTEGER; callers that need exact types keep the row.
func DecodeKey(b []byte) (Value, []byte, error) {
	if len(b) == 0 {
		return Null, nil, ErrCorrupt
	}
	switch b[0] {
	case keyNull:
		return Null, b[1:], nil
	case keyBool:
		if len(b) < 2 {
			return Null, nil, ErrCorrupt
		}
		return Bool(b[1] != 0), b[2:], nil
	case keyNum:
		if len(b) < 17 {
			return Null, nil, ErrCorrupt
		}
		fb := binary.BigEndian.Uint64(b[1:9])
		iv := int64(binary.BigEndian.Uint64(b[9:17]) ^ (1 << 63))
		var f float64
		if fb&(1<<63) != 0 {
			f = math.Float64frombits(fb &^ (1 << 63))
		} else {
			f = math.Float64frombits(^fb)
		}
		if f == math.Floor(f) && !math.IsInf(f, 0) && float64(iv) == f {
			return Int(iv), b[17:], nil
		}
		return Float(f), b[17:], nil
	case keyText:
		out := make([]byte, 0, 16)
		for i := 1; i < len(b); i++ {
			if b[i] != 0 {
				out = append(out, b[i])
				continue
			}
			if i+1 >= len(b) {
				return Null, nil, ErrCorrupt
			}
			switch b[i+1] {
			case 0xFF:
				out = append(out, 0)
				i++
			case 0x01:
				return Text(string(out)), b[i+2:], nil
			default:
				return Null, nil, ErrCorrupt
			}
		}
		return Null, nil, ErrCorrupt
	}
	return Null, nil, ErrCorrupt
}

// RowIDKey encodes a rowid as the 8-byte big-endian sortable key used by
// table trees.
func RowIDKey(id int64) []byte {
	return binary.BigEndian.AppendUint64(make([]byte, 0, 8), uint64(id)^(1<<63))
}

// DecodeRowIDKey is the inverse of RowIDKey.
func DecodeRowIDKey(b []byte) (int64, error) {
	if len(b) != 8 {
		return 0, ErrCorrupt
	}
	return int64(binary.BigEndian.Uint64(b) ^ (1 << 63)), nil
}
