// SPDX-License-Identifier: Apache-2.0

package hana

// Tables behind the scripted driver, for the v2 conformance suite.
//
// The stub answers a script by its exact SQL text; a planned read's SQL
// depends on the request, so these tables answer the statements this
// connector writes — the catalog queries, COUNT, the NTILE sample, and a
// SELECT with a partition list, a WHERE and an ORDER BY — by parsing them.
// The WHERE is parsed back into a connectv2.Expr, its CAST parameters typed
// by the column they are compared with, and evaluated by connectv2.Eval. So
// this checks the SQL the connector writes and the parameters it binds, in
// order; whether HANA evaluates that SQL as Eval does is what the live test
// checks.

import (
	"database/sql/driver"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xogtatech/artio-connect/connectv2"
)

type fakeColumn struct {
	name, hana    string
	length, scale any // int64 or nil, as SYS.TABLE_COLUMNS has them
	nullable      bool
}

type fakeTable struct {
	cols  []fakeColumn
	key   []string
	parts int // partitions; rows go to partition i%parts+1
	rows  [][]connectv2.Value
}

var (
	fakeMu     sync.Mutex
	fakeTables = map[string]*fakeTable{} // "SCHEMA.TABLE"
	fakeLog    []string                  // every data SELECT, for tests that look at the SQL
)

func addFakeTable(schema, name string, t *fakeTable) {
	fakeMu.Lock()
	defer fakeMu.Unlock()
	fakeTables[schema+"."+name] = t
}

func (t *fakeTable) schema() connectv2.Schema {
	s := connectv2.Schema{}
	for _, c := range t.cols {
		var p, sc int64
		if v, ok := c.length.(int64); ok {
			p = v
		}
		if v, ok := c.scale.(int64); ok {
			sc = v
		}
		typ, err := v2Type(c.hana, p, sc, c.length != nil && c.scale != nil)
		if err != nil {
			panic(err)
		}
		s.Columns = append(s.Columns, connectv2.Column{Name: c.name, Type: typ, NotNull: !c.nullable})
	}

	return s
}

// fakeQuery answers q when it is one of the statements the v2 side writes.
func fakeQuery(q string, args []any) (*stubRows, error) {
	fakeMu.Lock()
	defer fakeMu.Unlock()
	lookup := func(i, j int) *fakeTable { return fakeTables[args[i].(string)+"."+args[j].(string)] }
	switch q {
	case currentSchemaSQL:
		return &stubRows{s: script{cols: []string{"CURRENT_SCHEMA"}, rows: [][]driver.Value{{"FAKE"}}}}, nil
	case tableColumnsSQL:
		out := script{cols: []string{"COLUMN_NAME", "DATA_TYPE_NAME", "LENGTH", "SCALE", "IS_NULLABLE"}}
		if t := lookup(0, 1); t != nil {
			for _, c := range t.cols {
				out.rows = append(out.rows, []driver.Value{c.name, c.hana, c.length, c.scale,
					strings.ToUpper(strconv.FormatBool(c.nullable))})
			}
		}
		return &stubRows{s: out}, nil
	case viewColumnsSQL:
		return &stubRows{s: script{cols: []string{"COLUMN_NAME", "DATA_TYPE_NAME", "LENGTH", "SCALE", "IS_NULLABLE"}}}, nil
	case primaryKeySQL:
		out := script{cols: []string{"COLUMN_NAME"}}
		if t := lookup(0, 1); t != nil {
			for _, k := range t.key {
				out.rows = append(out.rows, []driver.Value{k})
			}
		}
		return &stubRows{s: out}, nil
	case partitionsSQL:
		out := script{cols: []string{"PART_ID"}}
		if t := lookup(0, 1); t != nil && t.parts > 1 {
			for p := 1; p <= t.parts; p++ {
				out.rows = append(out.rows, []driver.Value{int64(p)})
			}
		}
		return &stubRows{s: out}, nil
	}
	if rest, ok := strings.CutPrefix(q, "SELECT COUNT(*) FROM "); ok {
		t, err := fakeByName(rest)
		if err != nil {
			return nil, err
		}
		return &stubRows{s: script{cols: []string{"COUNT"}, rows: [][]driver.Value{{int64(len(t.rows))}}}}, nil
	}
	if strings.Contains(q, " NTILE(") {
		return fakeTiles(q)
	}
	if strings.HasPrefix(q, "SELECT ") {
		fakeLog = append(fakeLog, q)
		return fakeSelect(q, args)
	}

	return nil, fmt.Errorf("stub: no script for %s", q)
}

func fakeByName(quoted string) (*fakeTable, error) {
	p := &sqlParser{toks: tokenize(quoted)}
	schema, name := p.ident(), ""
	if p.peek() == "." {
		p.next()
		name = p.ident()
	}
	if p.err != nil || p.pos != len(p.toks) {
		return nil, fmt.Errorf("stub: %q is not a quoted table name", quoted)
	}
	t := fakeTables[schema+"."+name]
	if t == nil {
		return nil, fmt.Errorf("stub: no table %s.%s", schema, name)
	}

	return t, nil
}

// fakeTiles answers SELECT MIN(k) FROM (SELECT k, NTILE(n) OVER (ORDER BY k)
// AS ARTIO_TILE FROM t) GROUP BY ARTIO_TILE ORDER BY 1.
func fakeTiles(q string) (*stubRows, error) {
	_, after, _ := strings.Cut(q, " NTILE(")
	ns, after, _ := strings.Cut(after, ")")
	n, err := strconv.Atoi(ns)
	if err != nil {
		return nil, err
	}
	_, after, _ = strings.Cut(after, " AS ARTIO_TILE FROM ")
	name, _, _ := strings.Cut(after, ") GROUP BY")
	t, err := fakeByName(name)
	if err != nil {
		return nil, err
	}
	s := t.schema()
	k := s.Index(t.key[0])
	rows := append([][]connectv2.Value(nil), t.rows...)
	sort.SliceStable(rows, func(i, j int) bool { return less(s, k, rows[i], rows[j]) })
	out := script{cols: []string{"MIN"}}
	start := 0
	for tile := 0; tile < n && start < len(rows); tile++ {
		size := len(rows) / n
		if tile < len(rows)%n {
			size++
		}
		out.rows = append(out.rows, []driver.Value{toDriver(t.cols[k], rows[start][k])})
		start += size
	}

	return &stubRows{s: out}, nil
}

func less(s connectv2.Schema, col int, a, b []connectv2.Value) bool {
	return connectv2.Eval(connectv2.Lt(s.Columns[col].Name, literalOf(b[col])), s, a)
}

// literalOf makes a value usable as a literal: a decimal with the fewest
// digits.
func literalOf(v connectv2.Value) connectv2.Value {
	if v.Kind == connectv2.KindDecimal && strings.Contains(v.Str, ".") {
		v.Str = strings.TrimRight(strings.TrimRight(v.Str, "0"), ".")
	}

	return v
}

func fakeSelect(q string, args []any) (*stubRows, error) {
	p := &sqlParser{toks: tokenize(q), args: args}
	p.want("SELECT")
	var cols []string
	for {
		cols = append(cols, p.ident())
		if p.peek() != "," {
			break
		}
		p.next()
	}
	p.want("FROM")
	schema := p.ident()
	p.want(".")
	tname := p.ident()
	if p.err != nil {
		return nil, p.err
	}
	t := fakeTables[schema+"."+tname]
	if t == nil {
		return nil, fmt.Errorf("stub: no table %s.%s", schema, tname)
	}
	p.schema = t.schema()
	var parts map[int]bool
	if p.peek() == "PARTITION" {
		p.next()
		p.want("(")
		parts = map[int]bool{}
		for p.err == nil {
			n, _ := strconv.Atoi(p.next())
			parts[n] = true
			if p.next() == ")" {
				break
			}
		}
	}
	var conds []connectv2.Expr
	if p.peek() == "WHERE" {
		p.next()
		conds = append(conds, p.expr())
		for p.peek() == "AND" {
			p.next()
			conds = append(conds, p.expr())
		}
	}
	var order []int
	if p.peek() == "ORDER" {
		p.next()
		p.want("BY")
		for {
			order = append(order, p.schema.Index(p.ident()))
			if p.peek() != "," {
				break
			}
			p.next()
		}
	}
	if p.err == nil && (p.pos != len(p.toks) || p.arg != len(args)) {
		p.err = fmt.Errorf("stub: %d tokens and %d parameters left over in %s", len(p.toks)-p.pos, len(args)-p.arg, q)
	}
	if p.err != nil {
		return nil, p.err
	}
	var keep [][]connectv2.Value
	for i, r := range t.rows {
		if parts != nil && !parts[i%t.parts+1] {
			continue
		}
		ok := true
		for _, c := range conds {
			if !connectv2.Eval(c, p.schema, r) {
				ok = false
			}
		}
		if ok {
			keep = append(keep, r)
		}
	}
	sort.SliceStable(keep, func(i, j int) bool {
		for _, c := range order {
			if less(p.schema, c, keep[i], keep[j]) {
				return true
			}
			if less(p.schema, c, keep[j], keep[i]) {
				return false
			}
		}
		return false
	})
	out := script{cols: cols}
	for _, r := range keep {
		row := make([]driver.Value, len(cols))
		for i, c := range cols {
			j := p.schema.Index(c)
			if j < 0 {
				return nil, fmt.Errorf("stub: no column %s", c)
			}
			row[i] = toDriver(t.cols[j], r[j])
		}
		out.rows = append(out.rows, row)
	}

	return &stubRows{s: out}, nil
}

// fakeDecimal is a decimal as go-hdb hands one over: database/sql's
// Decompose, coefficient and exponent.
type fakeDecimal struct {
	neg  bool
	coef *big.Int
	exp  int32
}

func (d fakeDecimal) Decompose([]byte) (byte, bool, []byte, int32) {
	return 0, d.neg, d.coef.Bytes(), d.exp
}

// toDriver is v as go-hdb would hand it over.
func toDriver(c fakeColumn, v connectv2.Value) driver.Value {
	if v.IsNull() {
		return nil
	}
	switch v.Kind {
	case connectv2.KindInt64:
		return v.Int
	case connectv2.KindFloat64:
		return v.Float
	case connectv2.KindBool:
		return v.Bool
	case connectv2.KindString:
		return v.Str
	case connectv2.KindBytes:
		return append([]byte(nil), v.Bytes...)
	case connectv2.KindDecimal:
		s := strings.TrimPrefix(v.Str, "-")
		i, f, _ := strings.Cut(s, ".")
		coef, _ := new(big.Int).SetString(i+f, 10)
		return fakeDecimal{neg: s != v.Str, coef: coef, exp: int32(-len(f))}
	case connectv2.KindDate:
		return connectv2.DateFromDays(v.Int)
	case connectv2.KindTime:
		return time.Unix(0, v.Int).UTC().AddDate(-1969, 0, 0) // go-hdb's TIME is on 0001-01-01
	case connectv2.KindTimestamp:
		return v.Time
	}
	panic("toDriver: " + string(v.Kind))
}

// The SQL the connector writes, read back.

func tokenize(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ':
			i++
		case c == '"':
			j := i + 1
			for j < len(s) {
				if s[j] == '"' {
					if j+1 < len(s) && s[j+1] == '"' {
						j += 2
						continue
					}
					break
				}
				j++
			}
			out = append(out, s[i:j+1])
			i = j + 1
		case strings.ContainsRune("(),.?=", rune(c)):
			out = append(out, string(c))
			i++
		case c == '<' || c == '>':
			if i+1 < len(s) && (s[i+1] == '=' || s[i+1] == '>') {
				out = append(out, s[i:i+2])
				i += 2
			} else {
				out = append(out, string(c))
				i++
			}
		default:
			j := i
			for j < len(s) && !strings.ContainsRune(` (),.?=<>"`, rune(s[j])) {
				j++
			}
			out = append(out, s[i:j])
			i = j
		}
	}

	return out
}

type sqlParser struct {
	toks   []string
	pos    int
	args   []any
	arg    int
	schema connectv2.Schema
	err    error
}

func (p *sqlParser) peek() string {
	if p.pos < len(p.toks) {
		return p.toks[p.pos]
	}

	return ""
}

func (p *sqlParser) next() string {
	t := p.peek()
	p.pos++

	return t
}

func (p *sqlParser) want(tok string) {
	if got := p.next(); got != tok && p.err == nil {
		p.err = fmt.Errorf("stub: want %q at token %d, got %q in %v", tok, p.pos-1, got, p.toks)
	}
}

func (p *sqlParser) ident() string {
	t := p.next()
	if !strings.HasPrefix(t, `"`) {
		if p.err == nil {
			p.err = fmt.Errorf("stub: %q is not a quoted identifier", t)
		}
		return ""
	}

	return strings.ReplaceAll(t[1:len(t)-1], `""`, `"`)
}

// expr: and (OR and)*
func (p *sqlParser) expr() connectv2.Expr {
	args := []connectv2.Expr{p.and()}
	for p.peek() == "OR" {
		p.next()
		args = append(args, p.and())
	}
	if len(args) == 1 {
		return args[0]
	}

	return connectv2.Or(args...)
}

func (p *sqlParser) and() connectv2.Expr {
	args := []connectv2.Expr{p.primary()}
	for p.peek() == "AND" {
		p.next()
		args = append(args, p.primary())
	}
	if len(args) == 1 {
		return args[0]
	}

	return connectv2.And(args...)
}

var exprOps = map[string]connectv2.Op{"=": connectv2.OpEq, "<>": connectv2.OpNe, "<": connectv2.OpLt,
	"<=": connectv2.OpLe, ">": connectv2.OpGt, ">=": connectv2.OpGe}

func (p *sqlParser) primary() connectv2.Expr {
	switch p.peek() {
	case "(":
		p.next()
		e := p.expr()
		p.want(")")
		return e
	case "1":
		p.next()
		p.want("=")
		p.want("0")
		return connectv2.In(p.schema.Columns[0].Name) // IN of nothing: false

	}
	col := p.ident()
	i := p.schema.Index(col)
	if i < 0 {
		if p.err == nil {
			p.err = fmt.Errorf("stub: no column %q", col)
		}
		return connectv2.Expr{}
	}
	t := p.schema.Columns[i].Type
	switch op := p.next(); op {
	case "IS":
		if p.peek() == "NOT" {
			p.next()
			p.want("NULL")
			return connectv2.IsNotNull(col)
		}
		p.want("NULL")
		return connectv2.IsNull(col)
	case "IN":
		p.want("(")
		var vals []connectv2.Value
		for p.err == nil {
			vals = append(vals, p.param(t))
			if p.next() == ")" {
				break
			}
		}
		return connectv2.In(col, vals...)
	default:
		o, ok := exprOps[op]
		if !ok && p.err == nil {
			p.err = fmt.Errorf("stub: %q is not an operator", op)
		}
		return connectv2.Expr{Op: o, Column: col, Value: p.param(t)}
	}
}

// param reads CAST(? AS TYPE[(n[, m])]) and the next argument, as a value of
// the column's type.
func (p *sqlParser) param(t connectv2.Type) connectv2.Value {
	p.want("CAST")
	p.want("(")
	p.want("?")
	p.want("AS")
	p.next()
	if p.peek() == "(" {
		for p.err == nil && p.next() != ")" {
		}
	}
	p.want(")")
	if p.arg >= len(p.args) {
		if p.err == nil {
			p.err = fmt.Errorf("stub: more parameters in the SQL than were bound")
		}
		return connectv2.Value{}
	}
	a := p.args[p.arg]
	p.arg++
	switch t.Kind {
	case connectv2.KindInt64:
		return connectv2.Int64Value(a.(int64))
	case connectv2.KindDecimal:
		return literalOf(connectv2.DecimalValue(a.(string)))
	case connectv2.KindFloat64:
		return connectv2.Float64Value(a.(float64))
	case connectv2.KindBool:
		return connectv2.BoolValue(a.(bool))
	case connectv2.KindString:
		return connectv2.StringValue(a.(string))
	case connectv2.KindBytes:
		return connectv2.BytesValue(a.([]byte))
	case connectv2.KindDate:
		d := a.(time.Time)
		return connectv2.DateValue(d.Year(), d.Month(), d.Day())
	case connectv2.KindTime:
		d := a.(time.Time)
		return connectv2.TimeValue(d.Hour(), d.Minute(), d.Second(), d.Nanosecond())
	case connectv2.KindTimestamp:
		return connectv2.TimestampValue(a.(time.Time))
	}
	if p.err == nil {
		p.err = fmt.Errorf("stub: no parameter for a %s", t)
	}

	return connectv2.Value{}
}

// render converts one driver value as a column of HANA type hana would, and
// writes it in its v1 text form; scale -1 is a decimal with none declared.
func render(raw any, hana string, scale int) (string, bool, error) {
	typ, err := v2Type(hana, 38, int64(scale), scale >= 0)
	if err != nil {
		return "", false, err
	}
	c := &column{Column: connectv2.Column{Name: "V", Type: typ}, hana: hana}
	v, err := cellValue(c, raw)
	if err != nil || v.IsNull() {
		return "", false, err
	}
	s, err := connectv2.FormatText(v, typ)

	return s, err == nil, err
}
