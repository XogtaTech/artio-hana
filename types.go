// SPDX-License-Identifier: Apache-2.0

package hana

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	sqldriver "database/sql/driver"

	hdb "github.com/SAP/go-hdb/driver"
	"github.com/xogtatech/artio-connect/connectv2"
)

// column is one column as this connector reads it: its contract type, and
// the HANA type it came from, which decides how a value is converted and
// which comparisons can be pushed down to the server.
type column struct {
	connectv2.Column
	hana string // HANA's type name, upper case: NVARCHAR, DECIMAL, SECONDDATE, ...
}

// v2Type maps a HANA type to the contract's. precision and scale are a
// decimal's, as the catalog or the driver reports them; ok false for either
// means "not declared" — HANA's floating DECIMAL and SMALLDECIMAL.
//
//	BOOLEAN                                bool
//	TINYINT SMALLINT INTEGER BIGINT        int64
//	REAL DOUBLE                            float64
//	DECIMAL(p,s), p <= 18                  decimal(p,s): an unscaled int64
//	DECIMAL(p,s), p > 18                   decimal(p,s): canonical text
//	DECIMAL, SMALLDECIMAL (floating)       decimal: canonical text, fewest digits
//	VARCHAR NVARCHAR CHAR NCHAR ALPHANUM
//	SHORTTEXT CLOB NCLOB TEXT              string
//	VARBINARY BINARY BLOB BINTEXT
//	ST_GEOMETRY ST_POINT                   bytes
//	DATE DAYDATE                           date
//	TIME SECONDTIME                        time
//	TIMESTAMP LONGDATE SECONDDATE          timestamp (HANA's have no zone)
func v2Type(hana string, precision, scale int64, declared bool) (connectv2.Type, error) {
	switch hana {
	case "BOOLEAN":
		return connectv2.Bool, nil
	case "TINYINT", "SMALLINT", "INTEGER", "INT", "BIGINT":
		return connectv2.Int64, nil
	case "REAL", "DOUBLE", "FLOAT":
		return connectv2.Float64, nil
	case "DECIMAL", "FIXED8", "FIXED12", "FIXED16":
		if declared && precision >= 1 && precision <= 38 && scale >= 0 && scale <= precision {
			return connectv2.Decimal(int(precision), int(scale)), nil
		}
		return connectv2.Decimal(0, 0), nil
	case "SMALLDECIMAL":
		return connectv2.Decimal(0, 0), nil
	case "VARCHAR", "NVARCHAR", "CHAR", "NCHAR", "ALPHANUM", "SHORTTEXT", "STRING", "NSTRING",
		"CLOB", "NCLOB", "TEXT":
		return connectv2.String, nil
	case "VARBINARY", "BINARY", "BSTRING", "BLOB", "BINTEXT", "ST_GEOMETRY", "ST_POINT":
		return connectv2.Bytes, nil
	case "DATE", "DAYDATE":
		return connectv2.Date, nil
	case "TIME", "SECONDTIME":
		return connectv2.Time, nil
	case "TIMESTAMP", "LONGDATE", "SECONDDATE":
		return connectv2.Timestamp, nil
	}

	return connectv2.Type{}, fmt.Errorf("no contract type for the HANA type %q; this is a gap in the "+
		"connector rather than in your data", hana)
}

// isLob is a type whose value the driver hands over as a locator to read.
func isLob(hana string) bool {
	switch hana {
	case "CLOB", "NCLOB", "TEXT", "BLOB", "BINTEXT", "NLOCATOR", "LOCATOR":
		return true
	}

	return false
}

// unwrap follows driver.Valuer, the standard library's escape hatch for a
// driver's own types — go-hdb's Decimal, NullDecimal, NullBytes, NullLob —
// to the value inside. Bounded, because a Valuer that returns itself would
// otherwise not terminate.
func unwrap(v any) (any, error) {
	for depth := 0; depth < 4 && v != nil; depth++ {
		if _, ok := v.(decimalDecomposer); ok {
			return v, nil // read directly, without the big.Rat a Valuer would make
		}
		valuer, ok := v.(sqldriver.Valuer)
		if !ok {
			break
		}
		inner, err := valuer.Value()
		if err != nil {
			return nil, fmt.Errorf("converting a %T: %w", v, err)
		}
		v = inner
	}

	return v, nil
}

// appendCell converts one value the driver produced and appends it to vec,
// whose column is col. nil, bare or wrapped, is null. A value of a Go type
// the column's type does not expect is an error naming both, never a guess:
// an earlier version of this connector printed go-hdb's Decimal with
// fmt.Sprint, and every amount came out as struct internals.
func appendCell(vec *connectv2.Vector, rows int, col *column, raw any, buf *[]byte) error {
	v, err := unwrap(raw)
	if err != nil {
		return err
	}
	if v != nil && isLob(col.hana) {
		var b []byte
		switch x := v.(type) {
		case []byte:
			// From Go 1.27 database/sql reads the LOB itself and hands over
			// its bytes, and go-hdb's ScanLobBytes is a no-op that leaves b
			// empty (from 1.28 it panics). Passing those bytes to it again
			// made every LOB an empty value on a Go 1.27 build.
			b = x
		case string:
			b = append((*buf)[:0], x...)
		default:
			b = (*buf)[:0]
			if err := hdb.ScanLobBytes(v, &b); err != nil {
				return fmt.Errorf("reading a %s: %w", col.hana, err)
			}
			*buf = b
		}
		if col.Type.Kind == connectv2.KindString {
			v = string(b)
		} else {
			v = append([]byte(nil), b...)
		}
	}
	if v == nil {
		if col.NotNull {
			return errors.New("a NULL in a column the catalog says is NOT NULL")
		}
		if vec.Valid == nil {
			vec.Valid = make([]bool, rows, max(2*rows, 64))
			for i := range vec.Valid {
				vec.Valid[i] = true
			}
		}
		vec.Valid = append(vec.Valid, false)
		appendZero(vec, col.Type)
		return nil
	}
	if vec.Valid != nil {
		vec.Valid = append(vec.Valid, true)
	}
	bad := func() error {
		return fmt.Errorf("a %T from a %s column; this is a gap in the connector rather than in your data", v, col.hana)
	}
	switch col.Type.Kind {
	case connectv2.KindBool:
		b, ok := v.(bool)
		if !ok {
			return bad()
		}
		vec.Bools = append(vec.Bools, b)
	case connectv2.KindInt64:
		n, ok := asInt64(v)
		if !ok {
			return bad()
		}
		vec.Ints = append(vec.Ints, n)
	case connectv2.KindFloat64:
		var f float64
		switch x := v.(type) {
		case float64:
			f = x
		case float32:
			f = float64(x)
		default:
			return bad()
		}
		if col.hana == "REAL" {
			f = real32(f)
		}
		vec.Floats = append(vec.Floats, f)
	case connectv2.KindDecimal:
		if col.Type.Unscaled() {
			u, err := unscaled(v, col.Type)
			if err != nil {
				return err
			}
			vec.Ints = append(vec.Ints, u)
			return nil
		}
		s, err := decimalString(v, col.Type)
		if err != nil {
			return err
		}
		vec.Strs = append(vec.Strs, s)
	case connectv2.KindString:
		var s string
		switch x := v.(type) {
		case string:
			s = x
		case []byte:
			s = string(x)
		default:
			return bad()
		}
		if !utf8.ValidString(s) {
			return errors.New("a string that is not UTF-8")
		}
		vec.Strs = append(vec.Strs, s)
	case connectv2.KindBytes:
		switch x := v.(type) {
		case []byte:
			vec.Bytes = append(vec.Bytes, x)
		case string:
			vec.Bytes = append(vec.Bytes, []byte(x))
		default:
			return bad()
		}
	case connectv2.KindDate:
		t, ok := v.(time.Time)
		if !ok {
			return bad()
		}
		vec.Ints = append(vec.Ints, connectv2.DaysFromDate(t.Year(), t.Month(), t.Day()))
	case connectv2.KindTime:
		t, ok := v.(time.Time)
		if !ok {
			return bad()
		}
		vec.Ints = append(vec.Ints, int64(t.Hour())*int64(time.Hour)+int64(t.Minute())*int64(time.Minute)+
			int64(t.Second())*int64(time.Second)+int64(t.Nanosecond()))
	case connectv2.KindTimestamp:
		t, ok := v.(time.Time)
		if !ok {
			return bad()
		}
		// HANA's timestamps have no zone; go-hdb hands them over as UTC, and
		// the contract holds a wall clock in time.UTC.
		vec.Times = append(vec.Times, time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(),
			t.Second(), t.Nanosecond(), time.UTC))
	default:
		return bad()
	}

	return nil
}

func appendZero(vec *connectv2.Vector, t connectv2.Type) {
	switch t.Kind {
	case connectv2.KindBool:
		vec.Bools = append(vec.Bools, false)
	case connectv2.KindInt64, connectv2.KindDate, connectv2.KindTime:
		vec.Ints = append(vec.Ints, 0)
	case connectv2.KindFloat64:
		vec.Floats = append(vec.Floats, 0)
	case connectv2.KindDecimal:
		if t.Unscaled() {
			vec.Ints = append(vec.Ints, 0)
		} else {
			vec.Strs = append(vec.Strs, "")
		}
	case connectv2.KindString:
		vec.Strs = append(vec.Strs, "")
	case connectv2.KindBytes:
		vec.Bytes = append(vec.Bytes, nil)
	case connectv2.KindTimestamp, connectv2.KindTimestampTZ:
		vec.Times = append(vec.Times, time.Time{})
	}
}

func asInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case int32:
		return int64(x), true
	case int16:
		return int64(x), true
	case int8:
		return int64(x), true
	case uint8:
		return int64(x), true
	case uint16:
		return int64(x), true
	case uint32:
		return int64(x), true
	}

	return 0, false
}

// real32 is a REAL as the decimal the column shows: go-hdb widens a REAL to
// float64, where 0.1 becomes 0.10000000149011612, digits the column never
// held. The shortest text that reads back as the same float32 is the value.
func real32(f float64) float64 {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return f
	}
	g, err := strconv.ParseFloat(strconv.FormatFloat(float64(float32(f)), 'g', -1, 32), 64)
	if err != nil {
		return f
	}

	return g
}

// decimalDecomposer is database/sql's interface for a decimal value: its
// form, sign, coefficient (big-endian) and base-10 exponent. go-hdb hands
// DECIMAL over this way.
type decimalDecomposer interface {
	Decompose(buf []byte) (form byte, negative bool, coefficient []byte, exponent int32)
}

var pow10 = func() [19]uint64 {
	var p [19]uint64
	p[0] = 1
	for i := 1; i < len(p); i++ {
		p[i] = p[i-1] * 10
	}
	return p
}()

// unscaled reads a DECIMAL(p<=18, s) value as the unscaled integer at the
// column's scale — 1234.50 is 123450 — straight from the driver's
// coefficient and exponent, with no big.Int and no text. A value with more
// fractional digits than the scale, or more digits than the precision, is an
// error: the column cannot hold one, so it is not this column's value.
func unscaled(v any, t connectv2.Type) (int64, error) {
	d, ok := v.(decimalDecomposer)
	if !ok {
		// A *big.Rat, from a driver.Valuer: not go-hdb's wire path.
		r, err := asRat(v)
		if err != nil {
			return 0, err
		}
		return connectv2.DecimalUnscaled(r.FloatString(t.Scale), t.Scale)
	}
	var stack [16]byte
	form, neg, coef, exp := d.Decompose(stack[:0])
	if form != 0 {
		return 0, fmt.Errorf("not a finite decimal (form %d)", form)
	}
	var u uint64
	for _, b := range coef {
		if u > math.MaxUint64>>8 {
			return 0, fmt.Errorf("a decimal of more than %d digits in a DECIMAL(%d,%d)", t.Precision, t.Precision, t.Scale)
		}
		u = u<<8 | uint64(b)
	}
	shift := int(exp) + t.Scale
	switch {
	case u == 0:
	case shift > 0:
		if shift > 18 || u > math.MaxUint64/pow10[shift] {
			return 0, fmt.Errorf("a decimal of more than %d digits in a DECIMAL(%d,%d)", t.Precision, t.Precision, t.Scale)
		}
		u *= pow10[shift]
	case shift < 0:
		if -shift > 18 || u%pow10[-shift] != 0 {
			return 0, fmt.Errorf("a decimal with more than %d fractional digits in a DECIMAL(%d,%d)",
				t.Scale, t.Precision, t.Scale)
		}
		u /= pow10[-shift]
	}
	if u >= pow10[t.Precision] {
		return 0, fmt.Errorf("a decimal of more than %d digits in a DECIMAL(%d,%d)", t.Precision, t.Precision, t.Scale)
	}
	if neg {
		return -int64(u), nil
	}

	return int64(u), nil
}

// decimalString is the canonical text of a decimal held as text: at the
// column's scale when it declares one, and with the fewest digits that are
// exact when it does not (HANA's floating DECIMAL).
func decimalString(v any, t connectv2.Type) (string, error) {
	d, ok := v.(decimalDecomposer)
	if !ok {
		r, err := asRat(v)
		if err != nil {
			return "", err
		}
		if t.Precision > 0 {
			return canonicalZero(r.FloatString(t.Scale)), nil
		}
		return canonicalZero(ratString(r, -1)), nil
	}
	form, neg, coef, exp := d.Decompose(nil)
	if form != 0 {
		return "", fmt.Errorf("not a finite decimal (form %d)", form)
	}
	var digits string
	if len(coef) <= 8 {
		var u uint64
		for _, b := range coef {
			u = u<<8 | uint64(b)
		}
		digits = strconv.FormatUint(u, 10)
	} else {
		digits = new(big.Int).SetBytes(coef).String()
	}
	scale := -int(exp)
	if t.Precision > 0 {
		switch {
		case scale < t.Scale:
			if digits != "0" {
				digits += strings.Repeat("0", t.Scale-scale)
			}
		case scale > t.Scale:
			cut := scale - t.Scale
			if len(digits) <= cut {
				digits = strings.Repeat("0", cut-len(digits)+1) + digits
			}
			if strings.Trim(digits[len(digits)-cut:], "0") != "" {
				return "", fmt.Errorf("a decimal with more than %d fractional digits in a %s", t.Scale, t)
			}
			digits = digits[:len(digits)-cut]
		}
		scale = t.Scale
	}
	s := placePoint(digits, scale)
	if t.Precision == 0 && strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	if neg {
		s = "-" + s
	}

	return canonicalZero(s), nil
}

// placePoint writes digits with scale of them after the point; a negative
// scale appends zeros.
func placePoint(digits string, scale int) string {
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		digits = "0"
	}
	if scale <= 0 {
		if digits == "0" {
			return "0"
		}
		return digits + strings.Repeat("0", -scale)
	}
	if len(digits) <= scale {
		digits = strings.Repeat("0", scale-len(digits)+1) + digits
	}

	return digits[:len(digits)-scale] + "." + digits[len(digits)-scale:]
}

// canonicalZero: zero is never negative.
func canonicalZero(s string) string {
	if strings.HasPrefix(s, "-") && strings.Trim(s[1:], "0.") == "" {
		return s[1:]
	}

	return s
}

func asRat(v any) (*big.Rat, error) {
	switch x := v.(type) {
	case *big.Rat:
		return x, nil
	case big.Rat:
		return &x, nil
	}

	return nil, fmt.Errorf("a %T where a decimal was expected", v)
}

// ratString writes an exact rational as a plain decimal: at scale when it
// is not negative, otherwise with the denominator's digits when it is a power
// of ten, and failing that the 34 digits of HANA's largest DECIMAL.
func ratString(r *big.Rat, scale int) string {
	if scale >= 0 {
		return r.FloatString(scale)
	}
	if r.IsInt() {
		return r.Num().String()
	}
	den := r.Denom()
	derived := 0
	for d := new(big.Int).Set(den); d.Cmp(big.NewInt(1)) > 0; derived++ {
		q, m := new(big.Int).QuoRem(d, big.NewInt(10), new(big.Int))
		if m.Sign() != 0 {
			return strings.TrimRight(strings.TrimRight(r.FloatString(34), "0"), ".")
		}
		d = q
	}

	return r.FloatString(derived)
}
