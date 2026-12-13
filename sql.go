// SPDX-License-Identifier: Apache-2.0

package hana

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/xogtatech/artio-connect/connectv2"
)

// Pushdown: which filters HANA evaluates exactly as connectv2.Eval does, and
// the SQL for them. Every literal is a bind parameter, wrapped in a CAST to
// a type that holds it exactly — HANA otherwise types a parameter from the
// column it is compared with, and a literal 1.005 compared with a
// DECIMAL(10,2) would be rounded to 1.01 before the comparison. Every
// identifier is quoted. No value is ever written into the SQL text.

// maxString is the longest NVARCHAR or VARBINARY a CAST may name.
const maxString = 5000

// pushable reports whether op on a column of this type, with these literals,
// is evaluated by HANA exactly as Eval evaluates it.
//
//   - Integers, fixed and floating DECIMAL, DOUBLE, DATE: every comparison.
//   - TIME, SECONDDATE: every comparison, when the literal is whole seconds
//     (the types hold no fraction, and a CAST would truncate one).
//     TIMESTAMP, LONGDATE: when the literal is a multiple of 100ns.
//   - NVARCHAR, VARCHAR, VARBINARY, BOOLEAN: equality only — eq, ne, in.
//     Equality in HANA is binary (case, accents, trailing spaces and
//     normalisation forms all distinct; live_test.go asserts it against a
//     server), but HANA orders strings by their CESU-8 bytes, which is
//     UTF-16 order, not the code-point order Eval uses, for characters above
//     U+FFFF — so lt, le, gt and ge on strings are not pushed down.
//   - REAL (HANA compares the float32, the contract holds the decimal the
//     column shows), CHAR and NCHAR (blank-padded), ALPHANUM, SHORTTEXT,
//     LOBs, spatial types: nothing but IS NULL and IS NOT NULL.
//   - A NaN or infinite float literal, or a decimal literal of more than 38
//     digits, is not pushed down.
func pushable(col *column, op connectv2.Op, lits []connectv2.Value) bool {
	equality := op == connectv2.OpEq || op == connectv2.OpNe || op == connectv2.OpIn
	switch col.hana {
	case "TINYINT", "SMALLINT", "INTEGER", "INT", "BIGINT", "DATE", "DAYDATE":
	case "DECIMAL", "FIXED8", "FIXED12", "FIXED16", "SMALLDECIMAL":
		for _, l := range lits {
			if p, _ := decimalShape(l.Str); p > 38 {
				return false
			}
		}
	case "DOUBLE", "FLOAT":
		for _, l := range lits {
			if math.IsNaN(l.Float) || math.IsInf(l.Float, 0) {
				return false
			}
		}
	case "TIME", "SECONDTIME":
		for _, l := range lits {
			if l.Int%int64(time.Second) != 0 {
				return false
			}
		}
	case "SECONDDATE", "TIMESTAMP", "LONGDATE":
		unit := 100
		if col.hana == "SECONDDATE" {
			unit = int(time.Second)
		}
		for _, l := range lits {
			if l.Time.Nanosecond()%unit != 0 || l.Time.Year() < 1 || l.Time.Year() > 9999 {
				return false
			}
		}
	case "NVARCHAR", "VARCHAR":
		if !equality {
			return false
		}
		for _, l := range lits {
			if len([]rune(l.Str)) > maxString {
				return false
			}
		}
	case "VARBINARY":
		if !equality {
			return false
		}
		for _, l := range lits {
			if len(l.Bytes) > maxString {
				return false
			}
		}
	case "BOOLEAN":
		return equality
	default:
		return false
	}

	return true
}

// decimalShape is the precision and scale a canonical decimal literal needs.
func decimalShape(s string) (precision, scale int) {
	s = strings.TrimPrefix(s, "-")
	intPart, frac, _ := strings.Cut(s, ".")
	intPart = strings.TrimLeft(intPart, "0")
	precision = len(intPart) + len(frac)
	if precision == 0 {
		precision = 1
	}

	return precision, len(frac)
}

// param is a literal as a bind parameter: the CAST that types it exactly,
// and the Go value go-hdb encodes for it.
func param(col *column, v connectv2.Value) (string, any) {
	switch col.Type.Kind {
	case connectv2.KindInt64:
		return "CAST(? AS BIGINT)", v.Int
	case connectv2.KindDecimal:
		p, s := decimalShape(v.Str)
		return "CAST(? AS DECIMAL(" + strconv.Itoa(p) + ", " + strconv.Itoa(s) + "))", v.Str
	case connectv2.KindFloat64:
		return "CAST(? AS DOUBLE)", v.Float
	case connectv2.KindBool:
		return "CAST(? AS BOOLEAN)", v.Bool
	case connectv2.KindString:
		return "CAST(? AS NVARCHAR(" + strconv.Itoa(maxString) + "))", v.Str
	case connectv2.KindBytes:
		return "CAST(? AS VARBINARY(" + strconv.Itoa(maxString) + "))", v.Bytes
	case connectv2.KindDate:
		return "CAST(? AS DATE)", connectv2.DateFromDays(v.Int)
	case connectv2.KindTime:
		return "CAST(? AS TIME)", time.Unix(0, v.Int).UTC()
	case connectv2.KindTimestamp:
		if col.hana == "SECONDDATE" {
			return "CAST(? AS SECONDDATE)", v.Time
		}
		return "CAST(? AS TIMESTAMP)", v.Time
	}

	panic("hana: no parameter for a " + col.Type.String())
}

var sqlOps = map[connectv2.Op]string{
	connectv2.OpEq: " = ", connectv2.OpNe: " <> ", connectv2.OpLt: " < ",
	connectv2.OpLe: " <= ", connectv2.OpGt: " > ", connectv2.OpGe: " >= ",
}

// where is a WHERE clause being built: conditions joined by AND, and their
// parameters in order.
type where struct {
	conds []string
	args  []any
}

func (w *where) add(cond string, args ...any) {
	w.conds = append(w.conds, cond)
	w.args = append(w.args, args...)
}

func (w *where) sql() string {
	if len(w.conds) == 0 {
		return ""
	}

	return " WHERE " + strings.Join(w.conds, " AND ")
}

// translate writes e as SQL over cols when every part of it can be pushed
// down; ok false otherwise, and nothing is written. e has passed Check.
func translate(e connectv2.Expr, cols map[string]*column) (sql string, args []any, ok bool) {
	switch e.Op {
	case connectv2.OpAnd, connectv2.OpOr:
		parts := make([]string, len(e.Args))
		for i, a := range e.Args {
			s, as, ok := translate(a, cols)
			if !ok {
				return "", nil, false
			}
			parts[i] = s
			args = append(args, as...)
		}
		joiner := " AND "
		if e.Op == connectv2.OpOr {
			joiner = " OR "
		}
		return "(" + strings.Join(parts, joiner) + ")", args, true
	}
	col := cols[e.Column]
	if col == nil {
		return "", nil, false
	}
	name := quoteIdent(col.Name)
	switch e.Op {
	case connectv2.OpIsNull:
		return "(" + name + " IS NULL)", nil, true
	case connectv2.OpIsNotNull:
		return "(" + name + " IS NOT NULL)", nil, true
	case connectv2.OpIn:
		if !pushable(col, e.Op, e.Values) {
			return "", nil, false
		}
		if len(e.Values) == 0 {
			return "(1 = 0)", nil, true // IN of nothing is false, and SQL has no empty list
		}
		ps := make([]string, len(e.Values))
		for i, v := range e.Values {
			p, a := param(col, v)
			ps[i] = p
			args = append(args, a)
		}
		return "(" + name + " IN (" + strings.Join(ps, ", ") + "))", args, true
	}
	op, known := sqlOps[e.Op]
	if !known || !pushable(col, e.Op, []connectv2.Value{e.Value}) {
		return "", nil, false
	}
	p, a := param(col, e.Value)

	return "(" + name + op + p + ")", []any{a}, true
}

// orderable is a type whose values this connector can bind back exactly, so
// that a key read from a row can bound a range or a resume position. The
// comparison there is HANA's own, matched with HANA's own ORDER BY, so a
// string key is fine although string orderings are not pushed down as
// filters.
func orderable(col *column) bool {
	switch col.hana {
	case "TINYINT", "SMALLINT", "INTEGER", "INT", "BIGINT", "DATE", "DAYDATE",
		"DECIMAL", "FIXED8", "FIXED12", "FIXED16", "SMALLDECIMAL", "DOUBLE", "FLOAT",
		"TIME", "SECONDTIME", "SECONDDATE", "TIMESTAMP", "LONGDATE", "NVARCHAR", "VARCHAR", "VARBINARY":
		return true
	}

	return false
}

// after is the condition "the key is after these values" in HANA's order:
// k1 > v1 OR (k1 = v1 AND k2 > v2) OR ...
func after(keys []*column, vals []connectv2.Value) (string, []any) {
	var ors []string
	var args []any
	for i := range keys {
		var ands []string
		for j := 0; j < i; j++ {
			p, a := param(keys[j], vals[j])
			ands = append(ands, quoteIdent(keys[j].Name)+" = "+p)
			args = append(args, a)
		}
		p, a := param(keys[i], vals[i])
		ands = append(ands, quoteIdent(keys[i].Name)+" > "+p)
		args = append(args, a)
		ors = append(ors, "("+strings.Join(ands, " AND ")+")")
	}

	return "(" + strings.Join(ors, " OR ") + ")", args
}

// fromClause is the table, restricted to some of its partitions.
func fromClause(table string, parts []int) string {
	if len(parts) == 0 {
		return table
	}
	ns := make([]string, len(parts))
	for i, p := range parts {
		ns[i] = strconv.Itoa(p)
	}

	return table + " PARTITION (" + strings.Join(ns, ", ") + ")"
}

func quotedList(cols []*column) string {
	ns := make([]string, len(cols))
	for i, c := range cols {
		ns[i] = quoteIdent(c.Name)
	}

	return strings.Join(ns, ", ")
}
