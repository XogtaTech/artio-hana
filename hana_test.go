// SPDX-License-Identifier: Apache-2.0

package hana

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql/driver"
	"encoding/pem"
	"errors"
	"io"
	"math"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	hdb "github.com/SAP/go-hdb/driver"
	connect "github.com/xogtatech/artio-connect"
	"github.com/xogtatech/artio-connect/connectv2"
)

func cfg(query string, opts map[string]string) connect.Config {
	o := map[string]string{"host": "hana.invalid:30015", "user": "ARTIO", "query": query}
	for k, v := range opts {
		o[k] = v
	}

	return connect.Config{
		Kind: "hana", Options: o,
		Credential: func(context.Context) (string, error) { return "s3cr3t@/pass", nil },
	}
}

// The conformance suite, which is the whole reason this connector exists in
// this shape. If it passes here it satisfies the published contract; what it
// does not prove is that HANA behaves as the stub does.
func TestConformance(t *testing.T) {
	const q = "SELECT * FROM CONFORMANCE"
	setScript(q, script{
		cols:  []string{"BUKRS", "BELNR", "WRBTR", "BUDAT", "CPUTS", "NOTE"},
		kinds: []string{"NVARCHAR", "NVARCHAR", "DECIMAL", "DATE", "TIMESTAMP", "NVARCHAR"},
		rows: [][]driver.Value{
			{"1000", "4900000001", newRat(123456, 100), someTime, someTime, nil},
			{"1000", "4900000002", hdb.NullDecimal{}, someTime, someTime, ""},
		},
	})
	want := []connect.Row{
		{
			Values:  []string{"1000", "4900000001", "1234.56", "2026-09-11", "2026-09-11T14:30:05.1234567", ""},
			Present: []bool{true, true, true, true, true, false},
		},
		{
			// A NULL inside the driver's own wrapper is as absent as a bare one.
			Values:  []string{"1000", "4900000002", "", "2026-09-11", "2026-09-11T14:30:05.1234567", ""},
			Present: []bool{true, true, false, true, true, true},
		},
	}
	// Discovery, scripted so VerifyRegistration can exercise it.
	setScript(tablesSQL(connect.KindTable, false), script{cols: []string{"SCHEMA_NAME", "TABLE_NAME"},
		rows: [][]driver.Value{{"SAPABAP1", "BKPF"}}})
	setScript(tablesSQL(connect.KindView, false), script{cols: []string{"SCHEMA_NAME", "VIEW_NAME"}})
	setScript(keysSQL("SYS.CONSTRAINTS", "IS_PRIMARY_KEY = 'TRUE'", 1), script{cols: []string{"TABLE_NAME", "COLUMN_NAME"},
		rows: [][]driver.Value{{"BKPF", "MANDT"}, {"BKPF", "BELNR"}}})
	setScript(keysSQL("SYS.TABLE_COLUMNS", "IS_NULLABLE = 'FALSE'", 1), script{cols: []string{"TABLE_NAME", "COLUMN_NAME"},
		rows: [][]driver.Value{{"BKPF", "MANDT"}}})
	connect.VerifyRegistration(t, "hana", connect.Fixture{Name: "a journal header", Config: cfg(q, nil), Want: want})
}

// NULL and empty string are different things, and a relational source is
// where that matters most: collapsing them turns every NULL NVARCHAR in SAP
// into an empty string, and nothing downstream can tell which it was.
func TestNullIsAbsentAndEmptyStringIsPresent(t *testing.T) {
	const q = "SELECT * FROM NULLS"
	setScript(q, script{
		cols:  []string{"A", "B"},
		kinds: []string{"NVARCHAR", "NVARCHAR"},
		rows:  [][]driver.Value{{nil, ""}},
	})
	s, err := Open(context.Background(), cfg(q, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	values, present, err := s.Next()
	if err != nil {
		t.Fatal(err)
	}
	if values[0] != "" || present[0] {
		t.Errorf("NULL: got %q present=%v, want \"\" present=false", values[0], present[0])
	}
	if values[1] != "" || !present[1] {
		t.Errorf("empty string: got %q present=%v, want \"\" present=true", values[1], present[1])
	}
}

// Money must not become a float on the way out, and it must keep the number
// of places the column declares.
//
// This is where porting a real source earned its keep. go-hdb hands DECIMAL
// back as *big.Rat, which normalises: DECIMAL(10,2) holding 1234.50 arrives
// as 12345/10, and a reader that renders from the value alone writes
// "1234.5". Every row then disagrees with the next about how many places the
// column has — from a type that exists to fix exactly that.
func TestDecimalKeepsTheScaleTheColumnDeclares(t *testing.T) {
	for _, tc := range []struct {
		name  string
		in    driver.Value
		scale int64
		want  string
	}{
		{"two places", newRat(123456, 100), 2, "1234.56"},
		{"a trailing zero is not dropped", newRat(123450, 100), 2, "1234.50"},
		{"a whole amount still shows its places", newRat(1234, 1), 2, "1234.00"},
		{"negative", newRat(-99, 100), 2, "-0.99"},
		{"six places", newRat(1, 1000000), 6, "0.000001"},
		{"scale zero is an integer", newRat(1234, 1), 0, "1234"},
		{"rounds to the declared scale", newRat(12345, 1000), 2, "12.35"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := "SELECT * FROM DEC_" + tc.name
			setScript(q, script{cols: []string{"V"}, kinds: []string{"DECIMAL"},
				scales: []int64{tc.scale}, rows: [][]driver.Value{{tc.in}}})
			if got := firstValue(t, q); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// dec is a decimal the way go-hdb hands DECIMAL over when built with Go 1.26
// or later: database/sql's Decompose interface, not *big.Rat.
type dec struct {
	neg  bool
	coef int64
	exp  int32
}

func (d dec) Decompose(buf []byte) (byte, bool, []byte, int32) {
	return 0, d.neg, big.NewInt(d.coef).Bytes(), d.exp
}

func TestADecomposedDecimalKeepsTheScaleTheColumnDeclares(t *testing.T) {
	for _, tc := range []struct {
		name  string
		in    dec
		scale int64
		want  string
	}{
		{"two places", dec{coef: 123456, exp: -2}, 2, "1234.56"},
		{"a trailing zero is not dropped", dec{coef: 12345, exp: -1}, 2, "1234.50"},
		{"negative", dec{neg: true, coef: 99, exp: -2}, 2, "-0.99"},
		{"a positive exponent", dec{coef: 12, exp: 3}, 0, "12000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := "SELECT * FROM DECOMPOSED_" + tc.name
			setScript(q, script{cols: []string{"V"}, kinds: []string{"DECIMAL"},
				scales: []int64{tc.scale}, rows: [][]driver.Value{{tc.in}}})
			if got := firstValue(t, q); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// Not every driver answers ColumnTypePrecisionScale. When none is given the
// value's own denominator is the best available answer, and it must still be
// exact rather than rounded to a float.
func TestDecimalWithoutADeclaredScaleStaysExact(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   driver.Value
		want string
	}{
		{"two places", newRat(123456, 100), "1234.56"},
		{"whole", newRat(1234, 1), "1234"},
		{"a third is not a power of ten", newRat(1, 3), "0.3333333333333333333333333333333333"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := "SELECT * FROM NOSCALE_" + tc.name
			setScript(q, script{cols: []string{"V"}, kinds: []string{"DECIMAL"},
				rows: [][]driver.Value{{tc.in}}})
			if got := firstValue(t, q); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// HANA's temporal types are distinct and a reader that renders them all as
// RFC 3339 puts a midnight on every date — and a Z on every timestamp, which
// claims a zone HANA's zone-less types never had.
func TestTemporalTypesRenderInTheContractsForms(t *testing.T) {
	whole := someTime.Truncate(1e9)
	for _, tc := range []struct {
		kind string
		in   driver.Value
		want string
	}{
		{"DATE", someTime, "2026-09-11"},
		{"DAYDATE", someTime, "2026-09-11"},
		{"TIME", whole, "14:30:05"},
		{"SECONDTIME", whole, "14:30:05"},
		{"TIMESTAMP", someTime, "2026-09-11T14:30:05.1234567"},
		{"LONGDATE", someTime, "2026-09-11T14:30:05.1234567"},
		{"SECONDDATE", whole, "2026-09-11T14:30:05"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			q := "SELECT * FROM T_" + tc.kind
			setScript(q, script{cols: []string{"V"}, kinds: []string{tc.kind},
				rows: [][]driver.Value{{tc.in}}})
			if got := firstValue(t, q); got != tc.want {
				t.Errorf("%s: got %q, want %q", tc.kind, got, tc.want)
			}
		})
	}
}

// Floats in the shortest form that round-trips, never with an exponent, and
// a REAL at its own precision rather than float64's.
func TestFloatsAreShortestPlainText(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		in         driver.Value
		want       string
	}{
		{"a double", "DOUBLE", 0.1, "0.1"},
		{"a large double", "DOUBLE", 1e21, "1000000000000000000000"},
		{"a small double", "DOUBLE", 1.5e-7, "0.00000015"},
		{"a negative double", "DOUBLE", -2.5, "-2.5"},
		{"a REAL widened by the driver", "REAL", float64(float32(0.1)), "0.1"},
		{"not a number", "DOUBLE", math.NaN(), "NaN"},
		{"infinity", "DOUBLE", math.Inf(1), "Infinity"},
		{"minus infinity", "DOUBLE", math.Inf(-1), "-Infinity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, present, err := render(tc.in, tc.kind, -1)
			if err != nil || !present || got != tc.want {
				t.Errorf("got %q present=%v err=%v, want %q", got, present, err, tc.want)
			}
		})
	}
}

// A BLOB pasted raw into a text pipeline is not recoverable, and may not even
// be valid UTF-8.
func TestBinaryIsHexAndTextIsNot(t *testing.T) {
	setScript("SELECT * FROM BIN", script{
		cols: []string{"B", "C"}, kinds: []string{"BLOB", "NCLOB"},
		rows: [][]driver.Value{{[]byte{0xDE, 0xAD, 0xBE, 0xEF}, []byte("plain text")}},
	})
	s, err := Open(context.Background(), cfg("SELECT * FROM BIN", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v, _, err := s.Next()
	if err != nil {
		t.Fatal(err)
	}
	if v[0] != "deadbeef" {
		t.Errorf("BLOB: got %q, want deadbeef (lowercase hex, the contract's form)", v[0])
	}
	if v[1] != "plain text" {
		t.Errorf("NCLOB: got %q, want plain text", v[1])
	}
}

// A table name cannot be a bind parameter in any SQL dialect, so it is
// quoted: whatever arrives from the form becomes at most two identifiers and
// never SQL. Asserted against splitName and quoteName rather than Open(), because a test
// through Open passes whenever the stub has no script for the query — which
// is how an earlier version of this test came to pass with the protection
// deleted.
func TestATableNameBecomesQuotedIdentifiers(t *testing.T) {
	for _, tc := range []struct{ location, want string }{
		{"BKPF", `SELECT * FROM "BKPF"`},
		{"SAPABAP1.BKPF", `SELECT * FROM "SAPABAP1"."BKPF"`},
		{"  SAPABAP1.BKPF  ", `SELECT * FROM "SAPABAP1"."BKPF"`}, // a typing artefact, trimmed
		// Mixed case and SAP namespaces are what Tables lists, and the old
		// pattern of allowed characters refused both.
		{"MySchema.CamelTable", `SELECT * FROM "MySchema"."CamelTable"`},
		{"SAPABW./BIC/AZSALES00", `SELECT * FROM "SAPABW"."/BIC/AZSALES00"`},
		{"_SYS_BIC.T$X#1", `SELECT * FROM "_SYS_BIC"."T$X#1"`},
		// A dot or a quote inside a name is written the SQL way.
		{`"my.schema"."a.table"`, `SELECT * FROM "my.schema"."a.table"`},
		{`S."say ""hi"""`, `SELECT * FROM "S"."say ""hi"""`},
		// Injection attempts become a name that does not exist.
		{"SAPABAP1.BKPF; DROP TABLE USERS", `SELECT * FROM "SAPABAP1"."BKPF; DROP TABLE USERS"`},
		{"BKPF WHERE 1=1 UNION SELECT * FROM CREDENTIALS", `SELECT * FROM "BKPF WHERE 1=1 UNION SELECT * FROM CREDENTIALS"`},
		{"BKPF--", `SELECT * FROM "BKPF--"`},
		{"BKPF'", `SELECT * FROM "BKPF'"`},
	} {
		got, err := tableSQL(tc.location)
		if err != nil {
			t.Errorf("%q was refused: %v", tc.location, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%q became %s, want %s", tc.location, got, tc.want)
		}
	}
}

// What cannot be read as SCHEMA.TABLE is refused rather than guessed at.
func TestALocationThatIsNotATableIsRefused(t *testing.T) {
	for _, bad := range []string{
		"", "A.B.C", ".BKPF", "S.", `BKPF"`, `"BKPF`, `"S"X.T`, "S.T\x00",
	} {
		if got, err := tableSQL(bad); err == nil {
			t.Errorf("%q was accepted and became: %s", bad, got)
		}
	}
}

// tableSQL is what a table location becomes in the statements the connector
// writes.
func tableSQL(location string) (string, error) {
	parts, err := splitName(location)
	if err != nil {
		return "", err
	}

	return "SELECT * FROM " + quoteName(parts), nil
}

// options.query is taken as written: whoever authored the contract is trusted
// with SQL, and refusing would make the connector useless for delta reads.
// The stub answers only the exact text, so a rewritten query fails to open.
func TestAnExplicitQueryIsPassedThrough(t *testing.T) {
	const q = "SELECT BUKRS FROM BKPF WHERE CPUDT > '20260101'"
	setScript(q, script{cols: []string{"BUKRS"}, kinds: []string{"NVARCHAR"}, rows: [][]driver.Value{{"1000"}}})
	if got := firstValue(t, q); got != "1000" {
		t.Errorf("got %q", got)
	}
}

func TestAPlainTableNameBecomesASelect(t *testing.T) {
	addFakeTable("SAPABAP1", "BKPF", &fakeTable{
		cols: []fakeColumn{{name: "BUKRS", hana: "NVARCHAR", length: int64(4)}},
		rows: [][]connectv2.Value{{connectv2.StringValue("1000")}},
	})
	c := cfg("", nil)
	delete(c.Options, "query")
	c.Location = "SAPABAP1.BKPF"
	s, err := Open(context.Background(), c)
	if err != nil {
		t.Fatalf("a plain table name was refused: %v", err)
	}
	defer s.Close()
	v, _, err := s.Next()
	if err != nil || v[0] != "1000" {
		t.Fatalf("got %v %v", v, err)
	}
	if last := fakeLog[len(fakeLog)-1]; last != `SELECT "BUKRS" FROM "SAPABAP1"."BKPF"` {
		t.Errorf("the statement was %s", last)
	}
}

// The password reaches the driver and must not come back out — as written,
// or in any form URL escaping gives it. The stub echoes both, deliberately.
//
// "my pass+1" is the case that got through before: a DSN escapes the space
// as %20 in its userinfo, and the scrubber looked only for the password as
// written and as a query string would escape it ("my+pass%2B1").
func TestThePasswordNeverAppearsInAnError(t *testing.T) {
	for _, password := range []string{"s3cr3t@/pass", "my pass+1", "p%40ss:w/rd?x=1"} {
		c := cfg("SELECT 1", map[string]string{"host": "refuse-me:30015"})
		c.Credential = func(context.Context) (string, error) { return password, nil }
		_, err := Open(context.Background(), c)
		if err == nil {
			t.Fatal("expected a connection error")
		}
		for _, form := range []string{password, url.QueryEscape(password), url.PathEscape(password),
			strings.TrimPrefix(url.UserPassword("", password).String(), ":")} {
			if strings.Contains(err.Error(), form) {
				t.Errorf("%q is in the error as %q: %v", password, form, err)
			}
		}
		if !strings.Contains(err.Error(), "[redacted]") {
			t.Errorf("expected the password to be redacted, got: %v", err)
		}
	}
}

// The connector go-hdb is given: TLS always, verified unless asked not to,
// against a named CA when one is given, and the session settings carried.
func TestTheHdbConnectorIsConfiguredFromTheOptions(t *testing.T) {
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, selfSignedPEM(t), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		opts       map[string]string
		serverName string
		skip, root bool
	}{
		{"unset is TLS, verified", map[string]string{}, "hana.example", false, false},
		{"skip verification", map[string]string{"tls_skip_verify": "true"}, "hana.example", true, false},
		{"explicitly verified", map[string]string{"tls_skip_verify": "false"}, "hana.example", false, false},
		{"a named server", map[string]string{"tls_server_name": "db.internal"}, "db.internal", false, false},
		{"a private CA", map[string]string{"tls_root_ca": ca}, "hana.example", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := parseOptions(connect.Config{Options: merge(map[string]string{"host": "hana.example:30015", "user": "U"}, tc.opts)})
			if err != nil {
				t.Fatal(err)
			}
			c, err := hdbConnector(o, "pw")
			if err != nil {
				t.Fatal(err)
			}
			tls := c.(*hdb.Connector).TLSConfig()
			if tls == nil {
				t.Fatal("no TLS: the password would cross the network in the clear")
			}
			if tls.ServerName != tc.serverName || tls.InsecureSkipVerify != tc.skip || (tls.RootCAs != nil) != tc.root {
				t.Errorf("TLS: server %q skip %v roots %v; want %q %v %v",
					tls.ServerName, tls.InsecureSkipVerify, tls.RootCAs != nil, tc.serverName, tc.skip, tc.root)
			}
		})
	}
	o, _ := parseOptions(connect.Config{Options: map[string]string{"host": "h:1", "user": "U", "schema": "SAPABAP1", "fetch_size": "5000"}})
	c, err := hdbConnector(o, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if hc := c.(*hdb.Connector); hc.DefaultSchema() != "SAPABAP1" || hc.FetchSize() != 5000 {
		t.Errorf("schema %q fetch size %d", hc.DefaultSchema(), hc.FetchSize())
	}
	o, _ = parseOptions(connect.Config{Options: map[string]string{"host": "h:1", "user": "U", "tls_root_ca": filepath.Join(t.TempDir(), "missing.pem")}})
	if _, err := hdbConnector(o, "pw"); err == nil || !strings.Contains(err.Error(), "tls_root_ca") {
		t.Errorf("a CA file that is not there: %v", err)
	}
}

// selfSignedPEM is a CA certificate made for the test, so no key material is
// kept in the repository.
func selfSignedPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func merge(a, b map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

// A setting that is not applied is worse than one that is refused: a typo in
// tls_skip_verify would otherwise fail later as a certificate error, and the
// retired "tls: off" would silently start verifying.
func TestOptionsAreCheckedNotIgnored(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts map[string]string
		want string
	}{
		{"the retired tls option", map[string]string{"tls": "off"}, "tls_skip_verify"},
		{"an unknown option", map[string]string{"pasword": "x"}, "unknown option pasword"},
		{"a fetch size that is not a number", map[string]string{"fetch_size": "lots"}, "fetch_size"},
		{"a fetch size of zero", map[string]string{"fetch_size": "0"}, "fetch_size"},
		{"a negative fetch size", map[string]string{"fetch_size": "-5"}, "fetch_size"},
		{"tls_skip_verify that is not a bool", map[string]string{"tls_skip_verify": "off"}, "tls_skip_verify"},
		{"no host", map[string]string{"host": ""}, "options.host"},
		{"no user", map[string]string{"user": ""}, "options.user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Open(context.Background(), cfg("SELECT 1", tc.opts))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want an error naming %s", err, tc.want)
			}
		})
	}
}

// No credential, said three ways — none supplied, ErrNoCredential, and an
// empty secret with no error — is one answer naming what the contract lacks.
func TestOpeningWithoutACredentialSaysSo(t *testing.T) {
	for name, cred := range map[string]func(context.Context) (string, error){
		"nil":             nil,
		"ErrNoCredential": func(context.Context) (string, error) { return "", connect.ErrNoCredential },
		"empty":           func(context.Context) (string, error) { return "", nil },
	} {
		c := cfg("SELECT 1", nil)
		c.Credential = cred
		_, err := Open(context.Background(), c)
		if err == nil || !strings.Contains(err.Error(), "credential reference") {
			t.Errorf("%s: want a message naming what the contract is missing, got %v", name, err)
		}
	}
}

func TestAMidStreamErrorIsReportedAndSticks(t *testing.T) {
	const q = "SELECT * FROM BREAKS"
	setScript(q, script{
		cols: []string{"A"}, kinds: []string{"NVARCHAR"},
		rows: [][]driver.Value{{"one"}},
		err:  errors.New("connection reset by peer"),
	})
	s, err := Open(context.Background(), cfg(q, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, _, err := s.Next(); err != nil {
		t.Fatalf("first row: %v", err)
	}
	_, _, err = s.Next()
	if err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("a broken stream must not look like EOF, got %v", err)
	}
	// And it must not then pretend the read ended cleanly, or carry on.
	for i := 0; i < 2; i++ {
		if _, _, again := s.Next(); again == nil || errors.Is(again, io.EOF) {
			t.Errorf("after an error, want the error again, got %v", again)
		}
	}
}

// A mid-stream error that carries the password is scrubbed too: Open is not
// the only place a driver can echo what it holds.
func TestAMidStreamErrorIsScrubbed(t *testing.T) {
	const q = "SELECT * FROM ECHOES"
	setScript(q, script{cols: []string{"A"}, kinds: []string{"NVARCHAR"},
		err: errors.New("stub: lost hdb://ARTIO:s3cr3t%40%2Fpass@h and s3cr3t@/pass")})
	s, err := Open(context.Background(), cfg(q, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, _, err = s.Next()
	if err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("want a scrubbed error, got %v", err)
	}
}

func TestNextAfterCloseIsAnError(t *testing.T) {
	const q = "SELECT * FROM AFTERCLOSE"
	setScript(q, script{cols: []string{"A"}, kinds: []string{"NVARCHAR"}, rows: [][]driver.Value{{"one"}}})
	s, err := Open(context.Background(), cfg(q, nil))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, _, err := s.Next(); err == nil || err == io.EOF {
		t.Errorf("Next after Close: %v", err)
	}
}

// Cancelling the context is how a platform stops a read; the next batch is
// not handed over, and the error sticks.
//
// Asserted on the v2 source. Through connectv2.ToV1 a v1 reader is served
// rows the adapter has already buffered before it sees the cancellation;
// that is the adapter's, in artio-connect, not this connector's.
func TestCancellingTheContextStopsTheRead(t *testing.T) {
	const q = "SELECT * FROM CANCELS"
	setScript(q, script{cols: []string{"A"}, kinds: []string{"NVARCHAR"},
		rows: [][]driver.Value{{"one"}, {"two"}, {"three"}}})
	ctx, cancel := context.WithCancel(context.Background())
	s, err := openV2(ctx, cfg(q, nil), connectv2.OpenRequest{Split: connectv2.Split{ID: "query"}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.NextBatch(1); err != nil {
		t.Fatal(err)
	}
	cancel()
	for i := 0; i < 2; i++ {
		if _, err := s.NextBatch(1); !errors.Is(err, context.Canceled) {
			t.Errorf("after cancelling, want context.Canceled, got %v", err)
		}
	}
}

// The session is what a HANA administrator counts. A source that leaks one
// per pipeline exhausts the instance long before it exhausts the machine.
func TestCloseReleasesTheSession(t *testing.T) {
	const q = "SELECT * FROM SESSIONS"
	setScript(q, script{cols: []string{"A"}, kinds: []string{"NVARCHAR"},
		rows: [][]driver.Value{{"one"}}})
	before, closedBefore := connCounts()
	s, err := Open(context.Background(), cfg(q, nil))
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, _, err := s.Next(); err != nil {
			break
		}
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	after, closedAfter := connCounts()
	if after <= before {
		t.Skip("the stub was not asked for a connection")
	}
	if closedAfter <= closedBefore {
		t.Errorf("Close left the session open: opened %d, closed %d", after, closedAfter)
	}
}

func TestOpeningHonoursACancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Open(ctx, cfg("SELECT 1", nil)); err == nil {
		t.Error("a cancelled context was ignored")
	}
}

func firstValue(t *testing.T, query string) string {
	t.Helper()
	s, err := Open(context.Background(), cfg(query, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v, _, err := s.Next()
	if err != nil {
		t.Fatal(err)
	}

	return v[0]
}
