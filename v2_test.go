// SPDX-License-Identifier: Apache-2.0

package hana

import (
	"context"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	connect "github.com/xogtatech/artio-connect"
	"github.com/xogtatech/artio-connect/connectv2"
)

// people is a table of every type the connector maps, with NULLs, an
// awkward string or two, and a NOT NULL timestamp to use as a watermark.
func people(parts int) *fakeTable {
	str, dec, ts := connectv2.StringValue, connectv2.DecimalValue, connectv2.TimestampValue
	at := func(h, m, s int) connectv2.Value { return connectv2.TimeValue(h, m, s, 0) }
	day := func(y int, m time.Month, d int) connectv2.Value { return connectv2.DateValue(y, m, d) }
	stamp := func(d, ns int) connectv2.Value { return ts(time.Date(2026, 9, d, 14, 30, 5, ns, time.UTC)) }
	n := connectv2.Value{}
	row := func(id int64, rest ...connectv2.Value) []connectv2.Value {
		return append([]connectv2.Value{connectv2.Int64Value(id)}, rest...)
	}

	return &fakeTable{
		cols: []fakeColumn{
			{name: "ID", hana: "INTEGER", length: int64(10), scale: int64(0)},
			{name: "NAME", hana: "NVARCHAR", length: int64(40), nullable: true},
			{name: "AMOUNT", hana: "DECIMAL", length: int64(10), scale: int64(2), nullable: true},
			{name: "BIG", hana: "DECIMAL", length: int64(30), scale: int64(3), nullable: true},
			{name: "FLOATING", hana: "DECIMAL", length: int64(34), nullable: true},
			{name: "SCORE", hana: "DOUBLE", nullable: true},
			{name: "BORN", hana: "DATE", nullable: true},
			{name: "AT", hana: "TIME", nullable: true},
			{name: "SEEN", hana: "TIMESTAMP", nullable: true},
			{name: "RAW", hana: "VARBINARY", length: int64(16), nullable: true},
			{name: "OK", hana: "BOOLEAN", nullable: true},
			{name: "UPDATED", hana: "SECONDDATE"},
		},
		key:   []string{"ID"},
		parts: parts,
		rows: [][]connectv2.Value{
			row(1, str("Ann"), dec("1234.50"), dec("12345678901234567890.123"), dec("0.1"), connectv2.Float64Value(0.1),
				day(1980, 2, 29), at(14, 30, 5), stamp(11, 123456700), connectv2.BytesValue([]byte{0xde, 0xad}),
				connectv2.BoolValue(true), stamp(1, 0)),
			row(2, str(""), dec("-0.99"), n, dec("12345678901234567890.5"), connectv2.Float64Value(-2.5),
				n, at(0, 0, 0), stamp(12, 0), connectv2.BytesValue([]byte{}), connectv2.BoolValue(false), stamp(2, 0)),
			row(3, n, n, dec("-0.001"), n, n, day(1969, 12, 31), n, n, n, n, stamp(3, 0)),
			row(4, str("ann"), dec("0.00"), dec("0.000"), dec("-7"), connectv2.Float64Value(1e21),
				day(1, 1, 1), at(23, 59, 59), stamp(13, 100), connectv2.BytesValue([]byte{0}), connectv2.BoolValue(true), stamp(3, 0)),
			row(5, str("Zoë 漢字 😀"), dec("99999999.99"), dec("1.500"), dec("100"), connectv2.Float64Value(math.Inf(-1)),
				day(9999, 12, 31), at(12, 0, 0), stamp(14, 999999900), connectv2.BytesValue([]byte{1, 2}), connectv2.BoolValue(false), stamp(4, 0)),
			row(6, str("Ann "), dec("-1234.50"), n, n, connectv2.Float64Value(0), n, n, n, n, n, stamp(5, 0)),
			row(7, str("line\nbreak \"quoted\""), dec("1.05"), dec("2.000"), dec("0.000001"), connectv2.Float64Value(1.5),
				day(2026, 1, 1), at(1, 2, 3), stamp(15, 0), n, connectv2.BoolValue(true), stamp(6, 0)),
		},
	}
}

// peopleSchema is people's schema written out, so the type mapping is
// checked against what it should be rather than against itself.
var peopleSchema = connectv2.Schema{Columns: []connectv2.Column{
	{Name: "ID", Type: connectv2.Int64, NotNull: true},
	{Name: "NAME", Type: connectv2.String},
	{Name: "AMOUNT", Type: connectv2.Decimal(10, 2)},
	{Name: "BIG", Type: connectv2.Decimal(30, 3)},
	{Name: "FLOATING", Type: connectv2.Decimal(0, 0)},
	{Name: "SCORE", Type: connectv2.Float64},
	{Name: "BORN", Type: connectv2.Date},
	{Name: "AT", Type: connectv2.Time},
	{Name: "SEEN", Type: connectv2.Timestamp},
	{Name: "RAW", Type: connectv2.Bytes},
	{Name: "OK", Type: connectv2.Bool},
	{Name: "UPDATED", Type: connectv2.Timestamp, NotNull: true},
}}

// orders has a two-column key, the first a string, so ranges and resume
// positions bind a string and a composite key.
func orders() *fakeTable {
	str, i64 := connectv2.StringValue, connectv2.Int64Value
	t := &fakeTable{
		cols: []fakeColumn{
			{name: "BUKRS", hana: "NVARCHAR", length: int64(4)},
			{name: "BELNR", hana: "BIGINT", length: int64(19), scale: int64(0)},
			{name: "NOTE", hana: "NVARCHAR", length: int64(20), nullable: true},
		},
		key: []string{"BUKRS", "BELNR"},
	}
	for _, c := range []string{"1000", "2000", "3000"} {
		for b := int64(1); b <= 3; b++ {
			t.rows = append(t.rows, []connectv2.Value{str(c), i64(b), str(c + "/" + string(rune('a'+b)))})
		}
	}
	return t
}

func textRows(t *testing.T, ft *fakeTable) []connect.Row {
	t.Helper()
	s := ft.schema()
	out := make([]connect.Row, len(ft.rows))
	for i, r := range ft.rows {
		out[i] = connect.Row{Values: make([]string, len(r)), Present: make([]bool, len(r))}
		for c, v := range r {
			if v.IsNull() {
				continue
			}
			text, err := connectv2.FormatText(v, s.Columns[c].Type)
			if err != nil {
				t.Fatal(err)
			}
			out[i].Values[c], out[i].Present[c] = text, true
		}
	}
	return out
}

func tableCfg(location string, opts map[string]string) connect.Config {
	c := cfg("", opts)
	delete(c.Options, "query")
	c.Location = location
	return c
}

func v2Fixtures(t *testing.T) []connectv2.Fixture {
	addFakeTable("ARTIO", "PEOPLE", people(0))
	addFakeTable("ARTIO", "PEOPLE_PARTS", people(3))
	addFakeTable("ARTIO", "ORDERS", orders())
	empty := people(0)
	empty.rows = nil
	addFakeTable("ARTIO", "EMPTY", empty)
	// CURRENT_SCHEMA is FAKE in the stub; the fixture that names no schema
	// is read from there.
	addFakeTable("FAKE", "PEOPLE", people(0))

	return fixturesFor(t, "ARTIO", tableCfg, people(0))
}

// fixturesFor is the v2 fixtures over schema's PEOPLE, PEOPLE_PARTS (the
// same rows, partitioned), ORDERS and EMPTY: the stub's tables, or a live
// server's.
func fixturesFor(t *testing.T, schema string, mk func(string, map[string]string) connect.Config, pp *fakeTable) []connectv2.Fixture {
	want := textRows(t, pp)
	str := connectv2.StringValue
	filters := [][]connectv2.Expr{
		{connectv2.Eq("NAME", str("Ann"))}, // not "ann", not "Ann "
		{connectv2.In("NAME", str("ann"), str("Zoë 漢字 😀"))},
		{connectv2.Lt("NAME", str("ann"))}, // an ordering on a string: not pushed, still right
		{connectv2.In("AMOUNT", connectv2.DecimalValue("1.05"), connectv2.DecimalValue("-0.99"))},
		{connectv2.Gt("AMOUNT", connectv2.DecimalValue("1.005"))},        // finer than the column's scale
		{connectv2.Lt("AMOUNT", connectv2.DecimalValue("100000000000"))}, // wider than its precision
		{connectv2.Ge("BIG", connectv2.DecimalValue("12345678901234567890"))},
		{connectv2.Ge("SEEN", connectv2.TimestampValue(time.Date(2026, 9, 13, 14, 30, 5, 100, time.UTC)))},
		{connectv2.Gt("SEEN", connectv2.TimestampValue(time.Date(2026, 9, 13, 14, 30, 5, 1, time.UTC)))}, // below 100ns: not pushed
		{connectv2.Le("AT", connectv2.TimeValue(12, 0, 0, 0))},
		{connectv2.Lt("AT", connectv2.TimeValue(12, 0, 0, 1))}, // a fraction TIME cannot hold: not pushed
		{connectv2.Gt("SCORE", connectv2.Float64Value(0))},
		{connectv2.Eq("RAW", connectv2.BytesValue([]byte{0}))},
		{connectv2.Eq("OK", connectv2.BoolValue(true)), connectv2.IsNotNull("BORN")},
		{connectv2.Ge("BORN", connectv2.DateValue(1970, 1, 1))},
		{connectv2.Ne("FLOATING", connectv2.DecimalValue("0.1"))},
		{connectv2.Gt("UPDATED", connectv2.TimestampValue(time.Date(2026, 9, 3, 14, 30, 5, 0, time.UTC)))},
		{connectv2.In("ID")},
		{connectv2.Or(connectv2.Eq("ID", connectv2.Int64Value(2)), connectv2.And(connectv2.Gt("ID", connectv2.Int64Value(5)), connectv2.IsNull("BORN")))},
	}
	fx := func(name, loc string, opts map[string]string, rows []connect.Row, s connectv2.Schema) connectv2.Fixture {
		return connectv2.Fixture{Name: name, Config: mk(loc, opts), Schema: s, Want: rows, Filters: filters}
	}
	ord := connectv2.Fixture{Name: "a two-column key", Config: mk(schema+".ORDERS", map[string]string{"split_rows": "4"}),
		Want: textRows(t, orders()), Filters: [][]connectv2.Expr{{connectv2.Eq("BUKRS", str("2000"))}}}

	return []connectv2.Fixture{
		fx("one split", schema+".PEOPLE", nil, want, peopleSchema),
		fx("key ranges and a watermark", schema+".PEOPLE", map[string]string{"split_rows": "2", "watermark": "UPDATED"}, want, peopleSchema),
		fx("partitions", schema+".PEOPLE_PARTS", nil, want, peopleSchema),
		fx("in the session's schema", "PEOPLE", map[string]string{"schema": schema, "split_rows": "3"}, want, peopleSchema),
		{Name: "empty", Config: mk(schema+".EMPTY", nil), Schema: peopleSchema},
		ord,
	}
}

// The v2 conformance suite against the scripted driver: types, projection,
// filters, splits, resume and the watermark, through the SQL the connector
// writes (fake_test.go reads it back).
func TestV2Conformance(t *testing.T) {
	fs := v2Fixtures(t)
	connectv2.VerifyRegistration(t, "hana", fs...)
}

// The v1 suite through the bridge, on the same tables: a v1 platform reads
// the v2 side as text rows.
func TestV1ThroughTheBridge(t *testing.T) {
	fs := v2Fixtures(t)
	var v1 []connect.Fixture
	for _, f := range fs {
		if f.Name == "partitions" {
			continue // read partition by partition, so not in key order, which the v1 suite compares
		}
		v1 = append(v1, connect.Fixture{Name: f.Name, Config: f.Config, Want: f.Want})
	}
	connect.Verify(t, Open, v1)
}

// What the plan says it pushed down, and the SQL that carries it.
func TestPushdownIsReportedAndBound(t *testing.T) {
	v2Fixtures(t)
	str := connectv2.StringValue
	req := connectv2.ReadRequest{
		Columns: []string{"NAME", "AMOUNT"},
		Filter: []connectv2.Expr{
			connectv2.Eq("NAME", str("Ann'; DROP TABLE X; --")),
			connectv2.Lt("NAME", str("b")),
			connectv2.Gt("AMOUNT", connectv2.DecimalValue("1.005")),
			connectv2.Lt("AMOUNT", connectv2.DecimalValue("1"+strings.Repeat("0", 40))),
			connectv2.IsNull("BORN"),
		},
	}
	c := tableCfg("ARTIO.PEOPLE", nil)
	p, err := plan(context.Background(), c, req)
	if err != nil {
		t.Fatal(err)
	}
	if want := []bool{true, false, true, false, true}; !equalBools(p.Applied, want) {
		t.Errorf("applied %v, want %v", p.Applied, want)
	}
	src, err := openV2(context.Background(), c, connectv2.OpenRequest{Read: req, Split: p.Splits[0]})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.NextBatch(10); err != io.EOF {
		t.Errorf("want no rows, got %v", err)
	}
	want := `SELECT "NAME", "AMOUNT", "ID" FROM "ARTIO"."PEOPLE" WHERE ("NAME" = CAST(? AS NVARCHAR(5000))) ` +
		`AND ("AMOUNT" > CAST(? AS DECIMAL(4, 3))) AND ("BORN" IS NULL) ORDER BY "ID"`
	if got := fakeLog[len(fakeLog)-1]; got != want {
		t.Errorf("SQL\n got %s\nwant %s", got, want)
	}
	args := argsOf(want)
	if len(args) != 2 || args[0] != "Ann'; DROP TABLE X; --" || args[1] != "1.005" {
		t.Errorf("bound %#v", args)
	}
}

func equalBools(a, b []bool) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Without options.resume the table is read unordered and no batch carries a
// token.
func TestResumeCanBeTurnedOff(t *testing.T) {
	v2Fixtures(t)
	c := tableCfg("ARTIO.PEOPLE", map[string]string{"resume": "false"})
	src, err := openV2(context.Background(), c, connectv2.OpenRequest{Split: connectv2.Split{ID: "all", Token: []byte("{}")}})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	b, err := src.NextBatch(100)
	if err != nil || b.Resume != nil || b.Rows != 7 {
		t.Fatalf("rows %v resume %q err %v", b, b.Resume, err)
	}
	if got := fakeLog[len(fakeLog)-1]; strings.Contains(got, "ORDER BY") {
		t.Errorf("an unordered read was ordered: %s", got)
	}
}

// A watermark must be a NOT NULL column.
func TestAWatermarkMustBeNotNull(t *testing.T) {
	v2Fixtures(t)
	for col, want := range map[string]string{"NAME": "nullable", "NOPE": "not a column"} {
		_, err := plan(context.Background(), tableCfg("ARTIO.PEOPLE", map[string]string{"watermark": col}), connectv2.ReadRequest{})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", col, err)
		}
	}
}

// A decimal of up to 18 digits is read from the coefficient the driver
// gives, at the column's scale, without math/big.
func TestUnscaledDecimals(t *testing.T) {
	for _, tc := range []struct {
		in   dec
		p, s int
		want int64
		bad  bool
	}{
		{dec{coef: 123450, exp: -2}, 10, 2, 123450, false},
		{dec{coef: 12345, exp: -1}, 10, 2, 123450, false},
		{dec{neg: true, coef: 99, exp: -2}, 10, 2, -99, false},
		{dec{coef: 12, exp: 3}, 10, 0, 12000, false},
		{dec{coef: 1234500, exp: -4}, 10, 2, 12345, false},
		{dec{coef: 12345, exp: -4}, 10, 2, 0, true}, // a digit the scale cannot hold
		{dec{coef: 999999999999999999, exp: 0}, 18, 0, 999999999999999999, false},
		{dec{coef: 1, exp: 18}, 18, 0, 0, true}, // more digits than the precision
	} {
		got, err := unscaled(tc.in, connectv2.Decimal(tc.p, tc.s))
		if tc.bad != (err != nil) || (!tc.bad && got != tc.want) {
			t.Errorf("%+v as decimal(%d,%d): %d %v", tc.in, tc.p, tc.s, got, err)
		}
	}
	allocs := testing.AllocsPerRun(100, func() { _, _ = unscaled(dec{coef: 123450, exp: -2}, connectv2.Decimal(10, 2)) })
	if allocs > 2 { // dec's own Decompose allocates its big.Int; the conversion adds nothing
		t.Errorf("%v allocations per decimal", allocs)
	}
}

// How a table is split: by its partitions, grouped when MaxSplits is
// smaller; else by key ranges of split_rows rows; else not at all.
func TestSplits(t *testing.T) {
	v2Fixtures(t)
	for _, tc := range []struct {
		loc  string
		opts map[string]string
		most int
		want string
	}{
		{"ARTIO.PEOPLE", nil, 0, "all"},
		{"ARTIO.PEOPLE", map[string]string{"split_rows": "2"}, 0, "range-1-of-4 range-2-of-4 range-3-of-4 range-4-of-4"},
		{"ARTIO.PEOPLE", map[string]string{"split_rows": "2"}, 2, "range-1-of-2 range-2-of-2"},
		{"ARTIO.PEOPLE", map[string]string{"split_rows": "2"}, 1, "all"},
		{"ARTIO.PEOPLE_PARTS", nil, 0, "partitions-1 partitions-2 partitions-3"},
		{"ARTIO.PEOPLE_PARTS", nil, 2, "partitions-1 partitions-2-3"},
	} {
		p, err := plan(context.Background(), tableCfg(tc.loc, tc.opts), connectv2.ReadRequest{MaxSplits: tc.most})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, s := range p.Splits {
			ids = append(ids, s.ID)
		}
		if got := strings.Join(ids, " "); got != tc.want {
			t.Errorf("%s %v max %d: %s, want %s", tc.loc, tc.opts, tc.most, got, tc.want)
		}
	}
}
