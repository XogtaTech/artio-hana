// SPDX-License-Identifier: Apache-2.0

// Package hana reads SAP HANA tables and queries through the published
// connector contract, github.com/xogtatech/artio-connect.
//
// Import it for its side effect; it registers itself as "hana":
//
//	import _ "github.com/xogtatech/artio-hana"
//
// It is written against the contract and nothing else, which is half the
// point: if a connector for a real, awkward, commercially important source
// needs something the contract does not offer, the contract is not finished.
// What it needed is written up in FINDINGS.md.
//
// The driver is SAP's own github.com/SAP/go-hdb — pure Go, Apache-2.0,
// speaking the HANA SQL Command Network Protocol directly. No cgo and no
// proprietary SAP client, which is what makes an Apache-2.0 connector for a
// proprietary database possible at all.
package hana

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	hdb "github.com/SAP/go-hdb/driver"
	connect "github.com/xogtatech/artio-connect"
)

func init() {
	connect.Register(connect.Registration{
		Kind:     "hana",
		Describe: "SAP HANA table or query, over the native protocol",
		Open:     Open,
		Tables:   Tables,
		Keys:     Keys,
	})
}

// options are the connector's settings, from Config.Options.
type options struct {
	host, user, query, schema string
	tlsSkipVerify             bool
	tlsRootCA, tlsServerName  string
	fetchSize                 int
}

// known lists every option, so a misspelt or retired one is an error rather
// than a setting silently not applied.
var known = map[string]bool{
	"host": true, "user": true, "query": true, "schema": true,
	"tls_skip_verify": true, "tls_root_ca": true, "tls_server_name": true, "fetch_size": true,
}

func parseOptions(cfg connect.Config) (options, error) {
	var bad []string
	for k := range cfg.Options {
		if k == "tls" {
			// Renamed before 0.1.0: "tls: off" read as "no TLS" and meant
			// "TLS without verification", which is the wrong thing to be
			// ambiguous about.
			return options{}, errors.New(`hana: the option "tls" is now "tls_skip_verify": "true" ` +
				`(TLS without checking the server's certificate); with neither, TLS is verified`)
		}
		if !known[k] {
			bad = append(bad, k)
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return options{}, fmt.Errorf("hana: unknown option %s; this connector takes host, user, "+
			"query, schema, tls_skip_verify, tls_root_ca, tls_server_name and fetch_size",
			strings.Join(bad, ", "))
	}
	get := func(k string) string { return strings.TrimSpace(cfg.Options[k]) }
	o := options{
		host: get("host"), user: get("user"), query: get("query"), schema: get("schema"),
		tlsRootCA: get("tls_root_ca"), tlsServerName: get("tls_server_name"),
	}
	if o.host == "" {
		return options{}, errors.New("hana: options.host is required, as host:port of the index server")
	}
	if o.user == "" {
		return options{}, errors.New("hana: options.user is required")
	}
	if v := get("tls_skip_verify"); v != "" {
		skip, err := strconv.ParseBool(v)
		if err != nil {
			return options{}, fmt.Errorf("hana: options.tls_skip_verify is %q; use true or false", v)
		}
		o.tlsSkipVerify = skip
	}
	if v := get("fetch_size"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return options{}, fmt.Errorf("hana: options.fetch_size is %q; it is a number of rows, above zero", v)
		}
		o.fetchSize = n
	}

	return o, nil
}

// newConnector builds the database/sql connector for one session. A variable
// so the connector's own tests can put a scripted driver behind it and run
// the whole conformance suite without a HANA instance; the alternative is a
// connector whose contract compliance is only ever checked by hand against a
// server nobody else has.
var newConnector = hdbConnector

// hdbConnector is go-hdb's connector, given the password directly.
//
// Not a DSN. A DSN is a string with the password inside it, and the first
// version of this connector built one: a password with a space in it went
// into the URL escaped, the driver echoed the URL in an error, and the
// scrubber — looking for the password as written — let it through. There is
// no string here to leak.
func hdbConnector(o options, password string) (sqldriver.Connector, error) {
	c := hdb.NewBasicAuthConnector(o.host, o.user, password)
	// TLS always. go-hdb speaks it only when configured to, and the default
	// of a reader of an ERP must not be a password crossing the network in
	// the clear. The server name is checked against the certificate unless
	// tls_skip_verify says not to.
	name := o.tlsServerName
	if name == "" {
		if h, _, err := net.SplitHostPort(o.host); err == nil {
			name = h
		} else {
			name = o.host
		}
	}
	var roots []string
	if o.tlsRootCA != "" {
		roots = []string{o.tlsRootCA}
	}
	if err := c.SetTLS(name, o.tlsSkipVerify, roots...); err != nil {
		return nil, fmt.Errorf("options.tls_root_ca: %w", err)
	}
	if o.schema != "" {
		c.SetDefaultSchema(o.schema)
	}
	if o.fetchSize > 0 {
		c.SetFetchSize(o.fetchSize)
	}

	return c, nil
}

// Open connects, runs the query, and prepares to stream the result.
//
// Config:
//
//	Location            the table: TABLE or SCHEMA.TABLE, each name exactly
//	                    as the catalog spells it, or in double quotes when
//	                    it contains a dot or a quote. Ignored when
//	                    Options["query"] is set.
//	Options["host"]     host:port of the HANA index server, required.
//	Options["user"]     database user, required.
//	Options["query"]    a SELECT to run instead of reading a table whole.
//	Options["schema"]   the session's default schema, for an unqualified
//	                    table or query.
//	Options["tls_skip_verify"]  "true" for TLS without checking the server's
//	                    certificate. Unset or "false", the certificate is
//	                    verified. TLS is never off.
//	Options["tls_root_ca"]      a PEM file of the CA that signed the
//	                    server's certificate, when it is not in the system's
//	                    trust store.
//	Options["tls_server_name"]  when the certificate names something other
//	                    than the host that was dialled.
//	Options["fetch_size"]  rows per round trip, a positive number; go-hdb's
//	                    default otherwise.
//	Credential          the password.
//
// The context bounds the whole read: the query runs under it, and
// cancelling it stops the read.
func Open(ctx context.Context, cfg connect.Config) (connect.Source, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o, err := parseOptions(cfg)
	if err != nil {
		return nil, err
	}
	query, err := statement(cfg)
	if err != nil {
		return nil, err
	}
	db, password, err := openDB(ctx, cfg, o)
	if err != nil {
		return nil, err
	}

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("hana: %s: %w", describeTarget(cfg), scrub(err, password))
	}
	cols, err := rows.Columns()
	if err != nil {
		rows.Close()
		db.Close()
		return nil, fmt.Errorf("hana: reading the result shape: %w", scrub(err, password))
	}
	if len(cols) == 0 {
		rows.Close()
		db.Close()
		return nil, fmt.Errorf("hana: %s returned no columns", describeTarget(cfg))
	}

	// Column types are asked for once and used to format dates and times
	// the way HANA means them. They are not always available — a driver may
	// decline — so every use of this is guarded.
	kinds := make([]string, len(cols))
	scales := make([]int, len(cols))
	for i := range scales {
		scales[i] = -1
	}
	if types, err := rows.ColumnTypes(); err == nil && len(types) == len(cols) {
		for i, t := range types {
			kinds[i] = strings.ToUpper(t.DatabaseTypeName())
			// The scale belongs to the column, not to the value: a decimal
			// type normalises, so 1234.50 from a DECIMAL(10,2) arrives with
			// nothing left in it to say the column had two places.
			if _, scale, ok := t.DecimalSize(); ok && scale >= 0 && scale <= 38 {
				scales[i] = int(scale)
			}
		}
	}

	s := &source{
		ctx: ctx, db: db, rows: rows, cols: cols, kinds: kinds, scales: scales,
		password: password,
		values:   make([]string, len(cols)),
		present:  make([]bool, len(cols)),
		scan:     make([]any, len(cols)),
		holders:  make([]any, len(cols)),
	}
	for i := range s.scan {
		s.scan[i] = &s.holders[i]
	}

	return s, nil
}

// openDB resolves the password and opens one HANA session. The password is
// returned only so errors can be scrubbed of it.
func openDB(ctx context.Context, cfg connect.Config, o options) (*sql.DB, string, error) {
	password, err := cfg.ResolveCredential(ctx)
	if errors.Is(err, connect.ErrNoCredential) {
		return nil, "", errors.New("hana: no password; the contract needs a credential " +
			"reference for this source (vault:, env: or file:)")
	}
	if err != nil {
		// The platform's own message, not the driver's. Nothing from the
		// credential path is put in an error by this connector.
		return nil, "", fmt.Errorf("hana: resolving the password: %w", err)
	}
	c, err := newConnector(o, password)
	if err != nil {
		return nil, "", fmt.Errorf("hana: connecting to %s: %w", o.host, scrub(err, password))
	}
	db := sql.OpenDB(c)
	// One connection. A source is read by one goroutine in order, and a pool
	// that opens five costs five HANA sessions per pipeline for no gain.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	return db, password, nil
}

// discoveryDB is openDB for the authoring calls, which need no table.
func discoveryDB(ctx context.Context, cfg connect.Config) (*sql.DB, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	o, err := parseOptions(cfg)
	if err != nil {
		return nil, "", err
	}

	return openDB(ctx, cfg, o)
}

// ownSchemas keeps HANA's own schemas out of a listing: never a source of
// business data, and hundreds of tables a person would have to scroll past.
// In the SQL, so the server does not send what would be thrown away.
const ownSchemas = "SCHEMA_NAME NOT IN ('SYS', 'UIS', 'HANA_XS_BASE') " +
	"AND LEFT(SCHEMA_NAME, 4) <> '_SYS' AND LEFT(SCHEMA_NAME, 4) <> 'SAP_' " +
	"AND LEFT(SCHEMA_NAME, 8) <> 'XSSQLCC_'"

// tablesSQL is the listing for one kind of object: of one schema when
// schema is set, otherwise of every schema but HANA's own.
func tablesSQL(kind string, bySchema bool) string {
	from, name := "SYS.TABLES", "TABLE_NAME"
	where := "IS_SYSTEM_TABLE = 'FALSE' AND "
	if kind == connect.KindView {
		from, name, where = "SYS.VIEWS", "VIEW_NAME", ""
	}
	if bySchema {
		where += "SCHEMA_NAME = ?"
	} else {
		where += ownSchemas
	}

	return "SELECT SCHEMA_NAME, " + name + " FROM " + from + " WHERE " + where +
		" ORDER BY SCHEMA_NAME, " + name
}

// Tables lists the tables and views a person could onboard: those of
// req.Schema when it is set, otherwise of every schema but HANA's own.
func Tables(ctx context.Context, cfg connect.Config, req connect.TablesRequest) ([]connect.Table, error) {
	db, password, err := discoveryDB(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	schema := strings.TrimSpace(req.Schema)
	var args []any
	if schema != "" {
		args = append(args, schema)
	}
	var out []connect.Table
	for _, kind := range []string{connect.KindTable, connect.KindView} {
		rows, err := db.QueryContext(ctx, tablesSQL(kind, schema != ""), args...)
		if err != nil {
			return nil, fmt.Errorf("hana: listing %ss: %w", kind, scrub(err, password))
		}
		for rows.Next() {
			var sch, name string
			if err := rows.Scan(&sch, &name); err != nil {
				rows.Close()
				return nil, fmt.Errorf("hana: listing %ss: %w", kind, scrub(err, password))
			}
			out = append(out, connect.Table{Schema: sch, Name: name, Kind: kind})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("hana: listing %ss: %w", kind, scrub(err, password))
		}
	}

	return out, nil
}

// keysSQL reads one kind of key column for one schema, and for the named
// tables only when there are any. Every name is a bind parameter.
func keysSQL(from, cond string, tables int) string {
	q := "SELECT TABLE_NAME, COLUMN_NAME FROM " + from + " WHERE SCHEMA_NAME = ? AND " + cond
	if tables > 0 {
		q += " AND TABLE_NAME IN (" + strings.TrimSuffix(strings.Repeat("?, ", tables), ", ") + ")"
	}

	return q + " ORDER BY TABLE_NAME, POSITION"
}

// Keys reports each table's primary key, in key order, and its NOT NULL
// columns: for req.Tables of req.Schema when they are given, otherwise for
// every table in req.Schema.
func Keys(ctx context.Context, cfg connect.Config, req connect.KeysRequest) ([]connect.TableKeys, error) {
	// The schema is a bind parameter, so any name is safe; only an empty one
	// is refused, because "every schema's keys" is not a question a person
	// onboarding one schema is asking.
	schema := req.Schema
	if strings.TrimSpace(schema) == "" {
		return nil, errors.New("hana: Keys needs a schema")
	}
	db, password, err := discoveryDB(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	args := []any{schema}
	for _, t := range req.Tables {
		args = append(args, t)
	}
	byTable := map[string]*connect.TableKeys{}
	var order []string
	collect := func(q string, add func(k *connect.TableKeys, col string)) error {
		rows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("hana: reading keys of %s: %w", schema, scrub(err, password))
		}
		defer rows.Close()
		for rows.Next() {
			var table, col string
			if err := rows.Scan(&table, &col); err != nil {
				return fmt.Errorf("hana: reading keys of %s: %w", schema, scrub(err, password))
			}
			k, ok := byTable[table]
			if !ok {
				k = &connect.TableKeys{Schema: schema, Name: table}
				byTable[table] = k
				order = append(order, table)
			}
			add(k, col)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("hana: reading keys of %s: %w", schema, scrub(err, password))
		}
		return nil
	}
	if err := collect(keysSQL("SYS.CONSTRAINTS", "IS_PRIMARY_KEY = 'TRUE'", len(req.Tables)),
		func(k *connect.TableKeys, col string) { k.PrimaryKey = append(k.PrimaryKey, col) }); err != nil {
		return nil, err
	}
	if err := collect(keysSQL("SYS.TABLE_COLUMNS", "IS_NULLABLE = 'FALSE'", len(req.Tables)),
		func(k *connect.TableKeys, col string) { k.NotNull = append(k.NotNull, col) }); err != nil {
		return nil, err
	}
	out := make([]connect.TableKeys, 0, len(order))
	for _, t := range order {
		out = append(out, *byTable[t])
	}

	return out, nil
}

// statement is the SQL that will actually run.
//
// A raw query is taken as given: whoever wrote the contract is trusted with
// SQL, and refusing to run one would make the connector useless for the
// delta reads that are most of what anybody wants from HANA. A table name is
// not trusted, because it is the field somebody fills in from a UI — so it is
// never interpolated as written, only as quoted identifiers.
func statement(cfg connect.Config) (string, error) {
	if q := strings.TrimSpace(cfg.Options["query"]); q != "" {
		return q, nil
	}
	parts, err := splitName(cfg.Location)
	if err != nil {
		return "", err
	}
	quoted := make([]string, len(parts))
	for i, p := range parts {
		quoted[i] = quoteIdent(p)
	}

	return "SELECT * FROM " + strings.Join(quoted, "."), nil
}

// quoteIdent makes any name a single SQL identifier. No dialect has a
// placeholder for an identifier, so a table name is either quoted or it is an
// injection — and a pattern of allowed characters, which this replaced,
// refused the mixed-case and SAP-namespace names (/BIC/AZSALES00) that
// Tables lists.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// splitName reads a location as TABLE or SCHEMA.TABLE. A part is taken
// exactly as written — case and all, as Tables reports it — up to the first
// dot; a part that holds a dot or a quote is written in double quotes, with
// "" for a quote, as in SQL.
func splitName(location string) ([]string, error) {
	s := strings.TrimSpace(location)
	if s == "" {
		return nil, errors.New("hana: give a table as the location, or options.query")
	}
	refuse := func(why string) ([]string, error) {
		return nil, fmt.Errorf("hana: %q is not a table name: %s; write SCHEMA.TABLE, "+
			"quote a name with a dot in it, or use options.query", location, why)
	}
	var parts []string
	for {
		var part string
		if strings.HasPrefix(s, `"`) {
			var b strings.Builder
			i, closed := 1, false
			for i < len(s) {
				if s[i] == '"' {
					if i+1 < len(s) && s[i+1] == '"' {
						b.WriteByte('"')
						i += 2
						continue
					}
					closed = true
					i++
					break
				}
				b.WriteByte(s[i])
				i++
			}
			if !closed {
				return refuse("a quote is not closed")
			}
			part, s = b.String(), strings.TrimLeftFunc(s[i:], unicode.IsSpace)
		} else {
			end := strings.IndexByte(s, '.')
			if end < 0 {
				end = len(s)
			}
			part, s = strings.TrimSpace(s[:end]), s[end:]
			if strings.Contains(part, `"`) {
				return refuse("a quote inside an unquoted name")
			}
		}
		if part == "" {
			return refuse("an empty name")
		}
		if strings.IndexFunc(part, unicode.IsControl) >= 0 {
			return refuse("a control character")
		}
		parts = append(parts, part)
		if s == "" {
			break
		}
		if s[0] != '.' {
			return refuse("text after a quoted name")
		}
		s = strings.TrimLeftFunc(s[1:], unicode.IsSpace)
	}
	if len(parts) > 2 {
		return refuse("more than SCHEMA.TABLE")
	}

	return parts, nil
}

func describeTarget(cfg connect.Config) string {
	if q := strings.TrimSpace(cfg.Options["query"]); q != "" {
		return "running the query"
	}

	return "reading " + strings.TrimSpace(cfg.Location)
}

// scrub removes the password from anything on its way to a caller.
//
// A backstop: the password is never put in a string by this connector, but
// drivers differ on what they echo and there is no way to know from here, so
// the check is unconditional — for the password as written and in each form
// URL escaping gives it, because an echoed connection URL carries the
// escaped one. An empty password is not searched for: strings.ReplaceAll
// with an empty old string inserts the replacement between every character.
func scrub(err error, password string) error {
	if err == nil || password == "" {
		return err
	}
	msg := err.Error()
	cleaned := msg
	for _, form := range secretForms(password) {
		cleaned = strings.ReplaceAll(cleaned, form, "[redacted]")
	}
	if cleaned == msg {
		return err
	}

	return errors.New(cleaned)
}

func secretForms(password string) []string {
	userinfo := strings.TrimPrefix(url.UserPassword("", password).String(), ":")
	forms := []string{password, url.QueryEscape(password), url.PathEscape(password), userinfo}
	// Longest first, so a form that contains another is replaced whole.
	sort.Slice(forms, func(i, j int) bool { return len(forms[i]) > len(forms[j]) })

	return forms
}

type source struct {
	ctx      context.Context
	db       *sql.DB
	rows     *sql.Rows
	cols     []string
	kinds    []string
	scales   []int
	password string // only to scrub errors; dropped at Close
	values   []string
	present  []bool
	scan     []any
	holders  []any
	err      error // the first failure, returned by every later Next
	done     bool
	closed   bool
}

var errClosed = errors.New("hana: Next called after Close")

func (s *source) Columns() []string { return s.cols }

func (s *source) Next() ([]string, []bool, error) {
	switch {
	case s.closed:
		return nil, nil, errClosed
	case s.err != nil:
		// Sticky. A platform's retry paths call Next again after an error,
		// and a source that resumed, or reported a clean end, would load
		// the rows before the failure twice or a truncated read as whole.
		return nil, nil, s.err
	case s.done:
		return nil, nil, io.EOF
	}
	// Checked here as well as by database/sql, which notices a cancelled
	// context on its own goroutine and may still hand over a buffered row
	// first; the contract says the next call fails.
	if err := s.ctx.Err(); err != nil {
		return s.fail(fmt.Errorf("hana: reading rows: %w", err))
	}
	if !s.rows.Next() {
		if err := s.rows.Err(); err != nil {
			return s.fail(fmt.Errorf("hana: reading rows: %w", scrub(err, s.password)))
		}
		if err := s.ctx.Err(); err != nil {
			return s.fail(fmt.Errorf("hana: reading rows: %w", err))
		}
		s.done = true

		return nil, nil, io.EOF
	}
	for i := range s.holders {
		s.holders[i] = nil
	}
	if err := s.rows.Scan(s.scan...); err != nil {
		return s.fail(fmt.Errorf("hana: scanning a row: %w", scrub(err, s.password)))
	}
	for i, v := range s.holders {
		// SQL NULL becomes absent, not empty — whether it arrives bare or
		// inside one of the driver's Null wrappers.
		//
		// The present slice was invented for JSONL, where a key can be
		// missing. It turns out to be exactly what a relational NULL needs:
		// the contract says an absent field becomes a NULL downstream and an
		// empty one an empty string, and that is precisely the distinction
		// HANA is making between NULL and ''.
		rendered, present, err := text(v, s.kindAt(i), s.scaleAt(i))
		if err != nil {
			return s.fail(fmt.Errorf("hana: column %s: %w", s.cols[i], err))
		}
		s.values[i], s.present[i] = rendered, present
	}

	return s.values, s.present, nil
}

func (s *source) fail(err error) ([]string, []bool, error) {
	s.err = err
	return nil, nil, err
}

func (s *source) kindAt(i int) string {
	if i < len(s.kinds) {
		return s.kinds[i]
	}

	return ""
}

// scaleAt is the column's declared decimal places, or -1 when the driver did
// not say.
func (s *source) scaleAt(i int) int {
	if i < len(s.scales) {
		return s.scales[i]
	}

	return -1
}

// Layouts for HANA's temporal types, in the contract's text forms. HANA has
// no zoned type, so a timestamp carries no zone designator: go-hdb hands it
// over as a UTC time.Time, and writing the Z that implies would claim a zone
// the column never had.
const (
	dateLayout      = "2006-01-02"
	timeLayout      = "15:04:05.999999999"
	timestampLayout = "2006-01-02T15:04:05.999999999"
)

// text renders one value in the contract's text form, and says whether it
// was present at all: a NULL, bare or wrapped, is absent.
//
// It returns an error rather than falling back to fmt.Sprint on a type it
// does not know. That fallback is what hid the bug this function was written
// with: go-hdb returns DECIMAL as its own driver.Decimal, which is
// `type Decimal big.Rat` — a named type, inheriting none of big.Rat's
// methods — and fmt.Sprint rendered it as "{{false [2469]} {false [2]}}".
// Every amount in an SAP system would have reached the warehouse as struct
// internals, looking like data. A wrong value is worse than an error here
// because nothing downstream can tell.
func text(v any, kind string, scale int) (string, bool, error) {
	// driver.Valuer first, which is the standard library's own escape hatch
	// for a driver's private types and covers go-hdb's Decimal, NullDecimal,
	// NullLob and NullBytes in one rule rather than four. Bounded, because a
	// Valuer that returns itself would otherwise not terminate.
	for depth := 0; depth < 4 && v != nil; depth++ {
		valuer, ok := v.(sqldriver.Valuer)
		if !ok {
			break
		}
		inner, err := valuer.Value()
		if err != nil {
			return "", false, fmt.Errorf("converting a %T: %w", v, err)
		}
		v = inner
	}
	if v == nil {
		return "", false, nil
	}

	switch t := v.(type) {
	case string:
		return t, true, nil
	case []byte:
		// NVARCHAR and CLOB arrive as bytes from some drivers and as string
		// from others. Binary columns are hex, because a BLOB pasted raw
		// into a text pipeline is not recoverable and may not be UTF-8.
		if isBinary(kind) {
			return hex.EncodeToString(t), true, nil
		}
		return string(t), true, nil
	case time.Time:
		switch kind {
		case "DATE", "DAYDATE":
			return t.Format(dateLayout), true, nil
		case "TIME", "SECONDTIME":
			return t.Format(timeLayout), true, nil
		default:
			// TIMESTAMP, SECONDDATE, LONGDATE: nanoseconds kept, so HANA's
			// seven fractional digits survive the trip.
			return t.Format(timestampLayout), true, nil
		}
	case bool:
		return strconv.FormatBool(t), true, nil
	case int64:
		return strconv.FormatInt(t, 10), true, nil
	case int:
		return strconv.Itoa(t), true, nil
	case int32:
		return strconv.FormatInt(int64(t), 10), true, nil
	case int16:
		return strconv.FormatInt(int64(t), 10), true, nil
	case int8:
		return strconv.FormatInt(int64(t), 10), true, nil
	case uint8:
		return strconv.FormatUint(uint64(t), 10), true, nil
	case float64:
		bits := 64
		if kind == "REAL" {
			bits = 32
		}
		return floatText(t, bits), true, nil
	case float32:
		return floatText(float64(t), 32), true, nil
	case *big.Rat:
		// An exact decimal, rendered at the column's declared scale so it
		// does not become a float on the way out — the one conversion that
		// silently changes money.
		return ratString(t, scale), true, nil
	case big.Rat:
		return ratString(&t, scale), true, nil
	case decimalDecomposer:
		// Built with Go 1.26 or later, go-hdb hands DECIMAL over as its own
		// decimal (database/sql's Decompose interface) rather than *big.Rat,
		// and every table with a money column failed on its first row.
		r, err := decomposedRat(t)
		if err != nil {
			return "", false, fmt.Errorf("a %s value: %w", kind, err)
		}
		return ratString(r, scale), true, nil
	default:
		return "", false, fmt.Errorf("no text form for a %T from a %s column; "+
			"this is a gap in the connector rather than in your data", v, kind)
	}
}

// floatText is the shortest form that parses back to the same value at the
// column's precision, without an exponent. A REAL is rendered at 32 bits: as
// a float64 its 0.1 is 0.10000000149011612, digits the column never held.
func floatText(f float64, bits int) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}

	return strconv.FormatFloat(f, 'f', -1, bits)
}

// ratString writes an exact rational as a plain decimal.
//
// The column's declared scale is used when the driver gave one, because the
// value cannot supply it: big.Rat normalises, so DECIMAL(10,2) holding
// 1234.50 arrives as 12345/10 and renders as "1234.5" — a declared cent
// shown as a tenth. Every row of that column then disagrees with the next
// about how many places it has, which is exactly what a fixed-scale type
// exists to prevent.
//
// Without a declared scale the denominator is used when it is a power of
// ten, and failing that enough digits to be exact.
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
			// Not a power of ten, so there is no exact short form. 34 is
			// HANA's maximum DECIMAL precision.
			return strings.TrimRight(strings.TrimRight(r.FloatString(34), "0"), ".")
		}
		d = q
	}

	return r.FloatString(derived)
}

// decimalDecomposer is database/sql's interface for a decimal value: its
// form, sign, coefficient (big-endian) and base-10 exponent.
type decimalDecomposer interface {
	Decompose(buf []byte) (form byte, negative bool, coefficient []byte, exponent int32)
}

func decomposedRat(d decimalDecomposer) (*big.Rat, error) {
	form, negative, coefficient, exponent := d.Decompose(nil)
	if form != 0 { // 1 infinite, 2 NaN: neither has a decimal text form
		return nil, fmt.Errorf("not a finite decimal (form %d)", form)
	}
	m := new(big.Int).SetBytes(coefficient)
	if negative {
		m.Neg(m)
	}
	ten := big.NewInt(10)
	if exponent >= 0 {
		return new(big.Rat).SetInt(m.Mul(m, new(big.Int).Exp(ten, big.NewInt(int64(exponent)), nil))), nil
	}
	return new(big.Rat).SetFrac(m, new(big.Int).Exp(ten, big.NewInt(int64(-exponent)), nil)), nil
}

func isBinary(kind string) bool {
	switch kind {
	case "BLOB", "VARBINARY", "BINARY", "BINTEXT", "ST_GEOMETRY", "ST_POINT":
		return true
	}

	return false
}

// Close releases the rows and the session, and is safe twice and after EOF
// because a platform closes on the error path as well as the happy one.
func (s *source) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	// The rows error is deliberately dropped: a closed result set that was
	// already drained reports the drain, and the caller has had that once.
	_ = s.rows.Close()
	err := scrub(s.db.Close(), s.password)
	// database/sql held the password inside the connector until now; this
	// copy, kept only for scrubbing, goes with it.
	s.password = ""
	if err != nil {
		return fmt.Errorf("hana: closing the session: %w", err)
	}

	return nil
}
