// SPDX-License-Identifier: Apache-2.0

package hana

// The same connector, against a real HANA.
//
// Skipped unless ARTIO_HANA_HOST, ARTIO_HANA_USER and ARTIO_HANA_PASSWORD
// name one, because a test that needs a server nobody has is a test that gets
// deleted. What it adds over the scripted driver is the half that cannot be
// stubbed: the wire protocol, go-hdb's connector and TLS, and HANA's own type
// names as they actually arrive.
//
//	ARTIO_HANA_HOST=hana.example:30015 \
//	ARTIO_HANA_USER=ARTIO ARTIO_HANA_PASSWORD=... \
//	go test -run TestLive ./...
//
// ARTIO_HANA_TLS_SKIP_VERIFY=true and ARTIO_HANA_TLS_ROOT_CA=<file> set the
// options of the same names, for a server whose certificate is self-signed.

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	connect "github.com/xogtatech/artio-connect"
	"github.com/xogtatech/artio-connect/connectv2"
)

func liveConfig(t *testing.T, query string) connect.Config {
	t.Helper()
	host := os.Getenv("ARTIO_HANA_HOST")
	user := os.Getenv("ARTIO_HANA_USER")
	password := os.Getenv("ARTIO_HANA_PASSWORD")
	if host == "" || user == "" || password == "" {
		t.Skip("set ARTIO_HANA_HOST, ARTIO_HANA_USER and ARTIO_HANA_PASSWORD to run this")
	}
	// The scripted driver is installed by the test binary; a live run goes
	// back to go-hdb, and puts the stub back for the tests after it.
	stub := newConnector
	newConnector = hdbConnector
	t.Cleanup(func() { newConnector = stub })

	opts := map[string]string{"host": host, "user": user}
	if query != "" {
		opts["query"] = query
	}
	if v := os.Getenv("ARTIO_HANA_TLS_SKIP_VERIFY"); v != "" {
		opts["tls_skip_verify"] = v
	}
	if v := os.Getenv("ARTIO_HANA_TLS_ROOT_CA"); v != "" {
		opts["tls_root_ca"] = v
	}

	return connect.Config{
		Kind:       "hana",
		Options:    opts,
		Credential: func(context.Context) (string, error) { return password, nil },
	}
}

// HANA's own literals, read back as text. This is the assertion the stub
// cannot make: that each type arrives in the contract's form when it comes
// off the wire rather than out of a script.
func TestLiveTypesArriveAsExpected(t *testing.T) {
	const q = `SELECT
		CAST('1234.50' AS DECIMAL(10,2))                       AS AMOUNT,
		CAST('2026-09-11' AS DATE)                             AS BOOKED,
		CAST(NULL AS NVARCHAR(10))                             AS MISSING,
		CAST('' AS NVARCHAR(10))                               AS EMPTY,
		CAST('text' AS NVARCHAR(10))                           AS PLAIN,
		CAST('2026-09-11 14:30:05.1234567' AS TIMESTAMP)       AS STAMPED,
		CAST('14:30:05' AS TIME)                               AS AT_TIME,
		CAST(0.1 AS DOUBLE)                                    AS RATIO,
		CAST(1e21 AS DOUBLE)                                   AS BIG,
		CAST(-42 AS BIGINT)                                    AS COUNTED,
		HEXTOBIN('DEADBEEF')                                   AS RAW,
		CAST(NULL AS DECIMAL(10,2))                            AS NO_AMOUNT
		FROM DUMMY`
	s, err := Open(context.Background(), liveConfig(t, q))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	values, present, err := s.Next()
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []struct {
		value   string
		present bool
	}{
		{"1234.50", true}, // the trailing zero the column declares
		{"2026-09-11", true},
		{"", false}, // NULL is absent
		{"", true},  // empty string is present
		{"text", true},
		{"2026-09-11T14:30:05.1234567", true}, // no zone: HANA's TIMESTAMP has none
		{"14:30:05", true},
		{"0.1", true},
		{"1000000000000000000000", true}, // no exponent
		{"-42", true},
		{"deadbeef", true}, // lowercase hex
		{"", false},        // a NULL DECIMAL is absent too
	} {
		if values[i] != want.value || present[i] != want.present {
			t.Errorf("column %d (%s): got %q present=%v, want %q present=%v",
				i, s.Columns()[i], values[i], present[i], want.value, want.present)
		}
	}
	if _, _, err := s.Next(); err != io.EOF {
		t.Errorf("want io.EOF after the one DUMMY row, got %v", err)
	}
}

// The full conformance suite, over the wire, discovery included.
func TestLiveConformance(t *testing.T) {
	const q = `SELECT 'a' AS C1, CAST(NULL AS NVARCHAR(1)) AS C2 FROM DUMMY`
	connect.VerifyRegistration(t, "hana", connect.Fixture{
		Name:   "one row from DUMMY",
		Config: liveConfig(t, q),
		Want: []connect.Row{{
			Values:  []string{"a", ""},
			Present: []bool{true, false},
		}},
	})
}

// A mixed-case table whose name has a slash in it, as SAP's namespaced
// tables do: listed by Tables, described by Keys, and read by name — the
// three the old pattern of allowed characters could not all do.
func TestLiveAnAwkwardTableNameIsReadable(t *testing.T) {
	cfg := liveConfig(t, "")
	o, err := parseOptions(cfg)
	if err != nil {
		t.Fatal(err)
	}
	password, _ := cfg.ResolveCredential(context.Background())
	c, err := hdbConnector(o, password)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(c)
	defer db.Close()
	const schema, table = "ARTIO_LIVE", "/ART/Mixed Case"
	ctx := context.Background()
	_, _ = db.ExecContext(ctx, `DROP SCHEMA "ARTIO_LIVE" CASCADE`)
	for _, ddl := range []string{
		`CREATE SCHEMA "ARTIO_LIVE"`,
		`CREATE COLUMN TABLE "ARTIO_LIVE"."/ART/Mixed Case" ("Id" INTEGER NOT NULL PRIMARY KEY, "Note" NVARCHAR(10))`,
		`INSERT INTO "ARTIO_LIVE"."/ART/Mixed Case" VALUES (1, 'one')`,
	} {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Skipf("this account cannot make a table to read (%v)", err)
		}
	}
	defer db.ExecContext(ctx, `DROP SCHEMA "ARTIO_LIVE" CASCADE`)

	tables, err := Tables(ctx, cfg, connect.TablesRequest{Schema: schema})
	if err != nil || len(tables) != 1 || tables[0].Name != table || tables[0].Kind != connect.KindTable {
		t.Fatalf("Tables of %s: %+v %v", schema, tables, err)
	}
	keys, err := Keys(ctx, cfg, connect.KeysRequest{Schema: schema, Tables: []string{table}})
	if err != nil || len(keys) != 1 || strings.Join(keys[0].PrimaryKey, ",") != "Id" || strings.Join(keys[0].NotNull, ",") != "Id" {
		t.Fatalf("Keys of %s: %+v %v", table, keys, err)
	}
	cfg.Location = schema + "." + table
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	values, _, err := s.Next()
	if err != nil || strings.Join(values, ",") != "1,one" {
		t.Fatalf("reading %s: %v %v", cfg.Location, values, err)
	}
}

// A wrong password must not come back carrying the password.
func TestLiveAuthFailureDoesNotEchoTheCredential(t *testing.T) {
	cfg := liveConfig(t, "SELECT 1 FROM DUMMY")
	const wrong = "definitely not the password-@/+"
	cfg.Credential = func(context.Context) (string, error) { return wrong, nil }
	_, err := Open(context.Background(), cfg)
	if err == nil {
		t.Fatal("a wrong password was accepted")
	}
	for _, form := range secretForms(wrong) {
		if strings.Contains(err.Error(), form) {
			t.Errorf("the password came back in the error: %v", err)
		}
	}
}

// liveDB is a session for setting up live fixtures.
func liveDB(t *testing.T) (*sql.DB, connect.Config) {
	t.Helper()
	cfg := liveConfig(t, "")
	o, err := parseOptions(cfg)
	if err != nil {
		t.Fatal(err)
	}
	password, _ := cfg.ResolveCredential(context.Background())
	c, err := hdbConnector(o, password)
	if err != nil {
		t.Fatal(err)
	}

	return sql.OpenDB(c), cfg
}

// ddlType is a fake column's type as HANA DDL.
func ddlType(c fakeColumn) string {
	switch c.hana {
	case "NVARCHAR", "VARBINARY":
		return fmt.Sprintf("%s(%d)", c.hana, c.length)
	case "DECIMAL":
		if c.scale == nil {
			return "DECIMAL"
		}
		return fmt.Sprintf("DECIMAL(%d,%d)", c.length, c.scale)
	}

	return c.hana
}

// createLive makes schema.name on the server as ft describes it, with its
// rows, partitioned by hash of the key when ft.parts says so.
func createLive(ctx context.Context, t *testing.T, db *sql.DB, schema, name string, ft *fakeTable) {
	t.Helper()
	var defs, keys, marks []string
	for _, c := range ft.cols {
		d := quoteIdent(c.name) + " " + ddlType(c)
		if !c.nullable {
			d += " NOT NULL"
		}
		defs = append(defs, d)
		marks = append(marks, "?")
	}
	for _, k := range ft.key {
		keys = append(keys, quoteIdent(k))
	}
	ddl := "CREATE COLUMN TABLE " + quoteName([]string{schema, name}) + " (" + strings.Join(defs, ", ") + // nosemgrep: go.lang.security.audit.database.string-formatted-query.string-formatted-query -- test only: identifiers from the test's own fixture, quoted
		", PRIMARY KEY (" + strings.Join(keys, ", ") + "))"
	if ft.parts > 1 {
		ddl += fmt.Sprintf(" PARTITION BY HASH (%s) PARTITIONS %d", keys[0], ft.parts)
	}
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		t.Fatalf("%s: %v", ddl, err)
	}
	s := ft.schema()
	ins := "INSERT INTO " + quoteName([]string{schema, name}) + " VALUES (" + strings.Join(marks, ", ") + ")" // nosemgrep: go.lang.security.audit.database.string-formatted-query.string-formatted-query -- test only: identifiers from the test's own fixture, quoted; values are bound
	for _, r := range ft.rows {
		args := make([]any, len(r))
		for i, v := range r {
			if !v.IsNull() {
				_, args[i] = param(&column{Column: s.Columns[i], hana: ft.cols[i].hana}, v)
			}
		}
		if _, err := db.ExecContext(ctx, ins, args...); err != nil {
			t.Fatalf("%s %v: %v", ins, r, err)
		}
	}
}

// livePeople is people with what HANA cannot store replaced: a DOUBLE holds
// no infinity.
func livePeople(parts int) *fakeTable {
	pp := people(parts)
	pp.rows[4][5] = connectv2.Float64Value(-1.5e300)
	return pp
}

// The v2 conformance suite over the wire: typed values, projection, filters
// pushed down as SQL with bound parameters, partitions, key ranges, resume
// tokens and a watermark — every claim the plan makes, checked against what
// HANA actually returns.
func TestLiveV2Conformance(t *testing.T) {
	db, base := liveDB(t)
	defer db.Close()
	ctx := context.Background()
	const schema = "ARTIO_V2"
	_, _ = db.ExecContext(ctx, `DROP SCHEMA "ARTIO_V2" CASCADE`)
	if _, err := db.ExecContext(ctx, `CREATE SCHEMA "ARTIO_V2"`); err != nil {
		t.Fatalf("this account cannot make a schema to read (%v)", err)
	}
	defer db.ExecContext(context.Background(), `DROP SCHEMA "ARTIO_V2" CASCADE`)
	createLive(ctx, t, db, schema, "PEOPLE", livePeople(0))
	createLive(ctx, t, db, schema, "PEOPLE_PARTS", livePeople(3))
	createLive(ctx, t, db, schema, "ORDERS", orders())
	empty := livePeople(0)
	empty.rows = nil
	createLive(ctx, t, db, schema, "EMPTY", empty)
	// M_CS_TABLES lists a column table's partitions once it is loaded.
	_, _ = db.ExecContext(ctx, `LOAD "ARTIO_V2"."PEOPLE_PARTS" ALL`)

	mk := func(loc string, opts map[string]string) connect.Config {
		c := base
		c.Options = map[string]string{}
		for k, v := range base.Options {
			c.Options[k] = v
		}
		for k, v := range opts {
			c.Options[k] = v
		}
		c.Location = loc
		return c
	}
	p, err := plan(ctx, mk(schema+".PEOPLE_PARTS", nil), connectv2.ReadRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Splits) != 3 || !strings.HasPrefix(p.Splits[0].ID, "partitions-") {
		t.Errorf("a table of three hash partitions was planned as %+v", p.Splits)
	}
	p, err = plan(ctx, mk(schema+".PEOPLE", map[string]string{"split_rows": "2"}), connectv2.ReadRequest{})
	if err != nil || len(p.Splits) != 4 {
		t.Errorf("seven rows in ranges of two: %+v %v", p.Splits, err)
	}
	connectv2.VerifyRegistration(t, "hana", fixturesFor(t, schema, mk, livePeople(0))...)
}

// HANA's string equality is binary: what the connector relies on to report
// eq, ne and in on NVARCHAR as applied. If any of these held, the
// pushdown would drop or add rows Eval would not.
func TestLiveStringEqualityIsBinary(t *testing.T) {
	db, _ := liveDB(t)
	defer db.Close()
	for _, pair := range [][2]string{
		{"a", "A"}, {"a", "a "}, {"a ", "a"}, {"é", "é"}, {"ß", "ss"}, {"a", "ａ"}, {"", " "},
	} {
		var n int
		err := db.QueryRowContext(context.Background(),
			"SELECT COUNT(*) FROM DUMMY WHERE CAST(? AS NVARCHAR(5000)) = CAST(? AS NVARCHAR(5000))", pair[0], pair[1]).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("HANA says %q = %q; string equality is not binary and must not be pushed down", pair[0], pair[1])
		}
	}
	var n int
	if err := db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM DUMMY WHERE CAST(? AS NVARCHAR(5000)) = CAST(? AS NVARCHAR(5000))", "Zoë 漢字 😀", "Zoë 漢字 😀").Scan(&n); err != nil || n != 1 {
		t.Errorf("a string is not equal to itself: %d %v", n, err)
	}
}

// Read throughput, v1 against v2, over the wire: the same table read as v1
// text rows (connect, through the bridge), as v2 typed batches in one split,
// and as v2 batches in four key-range splits read at once. Logged, not
// asserted: a shared CI runner's numbers are a comparison, not a promise.
func TestLiveThroughput(t *testing.T) {
	db, base := liveDB(t)
	defer db.Close()
	ctx := context.Background()
	const rows = 500_000
	_, _ = db.ExecContext(ctx, `DROP SCHEMA "ARTIO_BENCH" CASCADE`)
	for _, ddl := range []string{
		`CREATE SCHEMA "ARTIO_BENCH"`,
		`CREATE COLUMN TABLE "ARTIO_BENCH"."T" ("ID" BIGINT PRIMARY KEY, "AMOUNT" DECIMAL(15,2) NOT NULL,
			"NAME" NVARCHAR(30), "AT" TIMESTAMP)`,
		fmt.Sprintf(`INSERT INTO "ARTIO_BENCH"."T" SELECT GENERATED_PERIOD_START,
			CAST(GENERATED_PERIOD_START AS DECIMAL(15,2)), 'name ' || TO_NVARCHAR(GENERATED_PERIOD_START),
			ADD_SECONDS(TO_TIMESTAMP('2026-01-01 00:00:00'), GENERATED_PERIOD_START)
			FROM SERIES_GENERATE_INTEGER(1, 1, %d)`, rows+1),
	} {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	defer db.ExecContext(context.Background(), `DROP SCHEMA "ARTIO_BENCH" CASCADE`)
	cfg := base
	cfg.Options = map[string]string{"split_rows": fmt.Sprint(rows / 4)}
	for k, v := range base.Options {
		cfg.Options[k] = v
	}
	cfg.Location = "ARTIO_BENCH.T"

	report := func(what string, n int, start time.Time) {
		d := time.Since(start)
		t.Logf("%-34s %d rows in %v: %.0f rows/s", what, n, d.Round(time.Millisecond), float64(n)/d.Seconds())
		if n != rows {
			t.Errorf("%s read %d rows, want %d", what, n, rows)
		}
	}
	start := time.Now()
	src, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for {
		if _, _, err := src.Next(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		n++
	}
	src.Close()
	report("v1 text rows (bridge), 4 splits", n, start)

	for _, most := range []int{1, 4} {
		start := time.Now()
		r, err := connectv2.Prepare(ctx, registration, cfg, connectv2.ReadRequest{MaxSplits: most})
		if err != nil {
			t.Fatal(err)
		}
		counts := make([]int, len(r.Plan.Splits))
		errs := make([]error, len(r.Plan.Splits))
		var wg sync.WaitGroup
		for i := range r.Plan.Splits {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				src, err := r.Open(ctx, i, nil)
				if err != nil {
					errs[i] = err
					return
				}
				defer src.Close()
				for {
					b, err := src.NextBatch(8192)
					if err == io.EOF {
						return
					}
					if err != nil {
						errs[i] = err
						return
					}
					counts[i] += b.Rows
				}
			}(i)
		}
		wg.Wait()
		total := 0
		for i := range counts {
			if errs[i] != nil {
				t.Fatal(errs[i])
			}
			total += counts[i]
		}
		report(fmt.Sprintf("v2 typed batches, %d split(s)", len(r.Plan.Splits)), total, start)
	}
}
