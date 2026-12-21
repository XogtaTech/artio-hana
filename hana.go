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
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode"

	hdb "github.com/SAP/go-hdb/driver"
	connect "github.com/xogtatech/artio-connect"
	"github.com/xogtatech/artio-connect/connectv2"
)

// options are the connector's settings, from Config.Options.
type options struct {
	host, user, query, schema string
	tlsSkipVerify             bool
	tlsRootCA, tlsServerName  string
	fetchSize                 int
	splitRows                 int
	watermark                 string
	resume                    bool
}

// known lists every option, so a misspelt or retired one is an error rather
// than a setting silently not applied.
var known = map[string]bool{
	"host": true, "user": true, "query": true, "schema": true,
	"tls_skip_verify": true, "tls_root_ca": true, "tls_server_name": true, "fetch_size": true,
	"split_rows": true, "watermark": true, "resume": true,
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
			"query, schema, tls_skip_verify, tls_root_ca, tls_server_name, fetch_size, split_rows, "+
			"watermark and resume",
			strings.Join(bad, ", "))
	}
	get := func(k string) string { return strings.TrimSpace(cfg.Options[k]) }
	o := options{
		host: get("host"), user: get("user"), query: get("query"), schema: get("schema"),
		tlsRootCA: get("tls_root_ca"), tlsServerName: get("tls_server_name"),
		splitRows: defaultSplitRows, watermark: get("watermark"), resume: true,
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
	if v := get("split_rows"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return options{}, fmt.Errorf("hana: options.split_rows is %q; it is a number of rows, above zero", v)
		}
		o.splitRows = n
	}
	if v := get("resume"); v != "" {
		r, err := strconv.ParseBool(v)
		if err != nil {
			return options{}, fmt.Errorf("hana: options.resume is %q; use true or false", v)
		}
		o.resume = r
	}

	return o, nil
}

// The connection's transport, as Transport reports it and the warning
// names it. TLS is never off; a HANA source is the customer's system, so
// skipping verification is allowed, and never silent.
const (
	TransportVerified   = connectv2.TransportTLSVerified
	TransportUnverified = connectv2.TransportTLSUnverified
)

// transport names what the connection's TLS settings come to.
func (o options) transport() string {
	if o.tlsSkipVerify {
		return TransportUnverified
	}

	return TransportVerified
}

// weakness is the warning a session's transport earns, naming the host,
// the setting and the transport; empty for verified TLS.
func (o options) weakness() string {
	if !o.tlsSkipVerify {
		return ""
	}

	return "TLS to " + o.host + " without verifying the server's certificate (options.tls_skip_verify); transport=" +
		TransportUnverified
}

// warn tells the platform about a weak choice a session made, once per
// session. It goes to standard error, which a platform running this
// connector as its own program forwards into its log, prefixed with the
// connector's name, and which a platform that compiles it in writes to its
// own. A variable for the tests.
var warn = func(msg string) { fmt.Fprintln(os.Stderr, "hana: WARNING: "+msg) }

// Transport reports, without connecting, the transport a connection's
// settings come to — TransportVerified or TransportUnverified — and the
// setting that weakened it. Every plan reports the same through the
// contract (connectv2.Plan.Transport), which is what a platform records
// with the read; each session also warns of a weakened one in the log. The
// error is the one Open would give for settings that do not parse.
func Transport(cfg connect.Config) (transport string, weakenedBy []string, err error) {
	o, err := parseOptions(cfg)
	if err != nil {
		return "", nil, err
	}

	return o.transport(), o.weakenedBy(), nil
}

// weakenedBy is the setting that weakened the transport, if any.
func (o options) weakenedBy() []string {
	if o.tlsSkipVerify {
		return []string{"options.tls_skip_verify"}
	}

	return nil
}

// planTransport is the transport every plan reports through the contract
// (connectv2.Plan.Transport), so a platform records it with the read
// whether it compiles this connector in or not: what Transport gives, and
// a note naming the host.
func (o options) planTransport() *connectv2.Transport {
	note := o.weakness()
	if note == "" {
		note = "TLS to " + o.host + " with the server's certificate verified"
	}

	return &connectv2.Transport{Value: o.transport(), Settings: o.weakenedBy(), Note: note}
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

// Open is the v1 contract's opener: the v2 read (see v2.go) as text rows.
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
//	                    certificate, warned on every session with
//	                    transport=tls-unverified. Unset or "false", the
//	                    certificate is verified. TLS is never off.
//	Options["tls_root_ca"]      a PEM file of the CA that signed the
//	                    server's certificate, when it is not in the system's
//	                    trust store.
//	Options["tls_server_name"]  when the certificate names something other
//	                    than the host that was dialled.
//	Options["fetch_size"]  rows per round trip, a positive number; go-hdb's
//	                    default otherwise.
//	Options["split_rows"]  rows per primary-key range split of an
//	                    unpartitioned table; 1000000 by default.
//	Options["watermark"]   a NOT NULL column to offer as the plan's
//	                    watermark, for incremental reads.
//	Options["resume"]   "false" to read a table unordered and give no resume
//	                    tokens; by default a table with a primary key is read
//	                    in key order so that a failed read can carry on.
//	Credential          the password.
//
// The context bounds the whole read: the query runs under it, and
// cancelling it stops the read.
func Open(ctx context.Context, cfg connect.Config) (connect.Source, error) {
	return v1.Open(ctx, cfg)
}

// v1 is this connector as a v1 platform sees it: the v2 side, adapted to
// text rows by artio-connect. One implementation, so the two cannot drift.
var v1 = connectv2.ToV1(registration)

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
	if w := o.weakness(); w != "" {
		warn(w)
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
				_ = rows.Close()
				return nil, fmt.Errorf("hana: listing %ss: %w", kind, scrub(err, password))
			}
			out = append(out, connect.Table{Schema: sch, Name: name, Kind: kind})
		}
		err = rows.Err()
		_ = rows.Close()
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

// quoteName writes SCHEMA.TABLE as quoted identifiers.
//
// A table name is not trusted, because it is the field somebody fills in
// from a UI — so it is never interpolated as written, only as quoted
// identifiers. (A raw options.query is taken as given: whoever wrote the
// contract is trusted with SQL.)
func quoteName(parts []string) string {
	quoted := make([]string, len(parts))
	for i, p := range parts {
		quoted[i] = quoteIdent(p)
	}

	return strings.Join(quoted, ".")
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
