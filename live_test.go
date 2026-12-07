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
	"io"
	"os"
	"strings"
	"testing"

	connect "github.com/xogtatech/artio-connect"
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
