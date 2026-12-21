// SPDX-License-Identifier: Apache-2.0

package hana

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	connect "github.com/xogtatech/artio-connect"
	"github.com/xogtatech/artio-connect/connectv2"
)

// The contract v2 side: typed columnar batches, projection and filter
// pushdown, splits and resume tokens. Registered with connectv2, which also
// registers it with package connect through connectv2.ToV1, so a v1 platform
// reads the same code as text rows in the v1 forms.
//
// What each capability covers:
//
//   - Projection: always. A table read selects only the columns asked for;
//     a query read runs the query as written and drops the rest here.
//   - Filter: on a table read, every conjunct pushable() accepts, as a WHERE
//     with bound parameters. Nothing on a query read.
//   - Partitions: a partitioned table is split by its partitions; any other
//     table with a primary key, by ranges of its first key column, one split
//     per options.split_rows rows. A query read, a view, and a table with no
//     key of a type that can bound a range, are one split.
//   - Resume: on a table with a primary key, every batch carries the last key
//     read, and a split reopened at a token reads the keys after it, in key
//     order. A query read, a view and a keyless table give no tokens; such a
//     read restarts from the beginning.
//   - Watermark: options.watermark names a NOT NULL column.
//
// Consistency: best effort, and declared so (no Snapshot capability; a read
// that requires a snapshot is refused before this connector is asked, and
// plan refuses one too). Each split is one SELECT, which HANA answers from
// one statement-level snapshot, so the rows of a split are one state of the
// source. Nothing is shared beyond the statement:
//
//   - A keyed table split by key ranges or partitions reads each split in its
//     own statement, each at its own moment; a split resumed at a token is a
//     new statement after the key, at a later moment.
//   - A partitioned table without a key is split by partitions the same way,
//     and gives no tokens: a failed split is read again from its start.
//   - A view, a query, and an unpartitioned table without a key are one
//     split, one statement: a read that finishes is one state of the source,
//     but a retry runs a new statement and reads the state of that moment,
//     and there is no snapshot to name or to read again.
//
// HANA keeps statement and transaction snapshots on one connection only;
// splits read by different connections and processes cannot share one.

var registration = connectv2.Registration{
	Kind:     "hana",
	Describe: "SAP HANA table or query, over the native protocol",
	Capabilities: connectv2.Capabilities{
		Projection: true, Filter: true, Partitions: true, Resume: true, Watermark: true,
	},
	Plan:   plan,
	Open:   openV2,
	Tables: Tables,
	Keys:   Keys,
}

func init() { connectv2.Register(registration) }

// defaultSplitRows is how many rows a primary-key range split holds unless
// options.split_rows says otherwise, and maxSplits the most a plan has.
const (
	defaultSplitRows = 1_000_000
	maxSplits        = 256
)

// table is what the catalog says about a table or view.
type table struct {
	name  string    // quoted: "SCHEMA"."TABLE"
	cols  []*column // in catalog order
	byKey map[string]*column
	key   []*column // the primary key, in key order; nil for a view or a keyless table
	parts []int     // partition numbers, when partitioned
	view  bool
}

func (t *table) schema() connectv2.Schema {
	s := connectv2.Schema{Columns: make([]connectv2.Column, len(t.cols))}
	for i, c := range t.cols {
		s.Columns[i] = c.Column
	}

	return s
}

// resumable is whether a read of t can be resumed: it has a key, and every
// key column can be bound back.
func (t *table) resumable(o options) bool {
	if !o.resume || len(t.key) == 0 {
		return false
	}
	for _, k := range t.key {
		if !orderable(k) {
			return false
		}
	}

	return true
}

// project resolves the requested columns, all when nil.
func (t *table) project(names []string) ([]*column, error) {
	if names == nil {
		return t.cols, nil
	}
	out := make([]*column, len(names))
	for i, n := range names {
		c := t.byKey[n]
		if c == nil {
			return nil, fmt.Errorf("hana: %s has no column %q", t.name, n)
		}
		out[i] = c
	}

	return out, nil
}

const (
	currentSchemaSQL = "SELECT CURRENT_SCHEMA FROM DUMMY"
	tableColumnsSQL  = "SELECT COLUMN_NAME, DATA_TYPE_NAME, LENGTH, SCALE, IS_NULLABLE FROM SYS.TABLE_COLUMNS " +
		"WHERE SCHEMA_NAME = ? AND TABLE_NAME = ? ORDER BY POSITION"
	viewColumnsSQL = "SELECT COLUMN_NAME, DATA_TYPE_NAME, LENGTH, SCALE, IS_NULLABLE FROM SYS.VIEW_COLUMNS " +
		"WHERE SCHEMA_NAME = ? AND VIEW_NAME = ? ORDER BY POSITION"
	primaryKeySQL = "SELECT COLUMN_NAME FROM SYS.CONSTRAINTS " +
		"WHERE SCHEMA_NAME = ? AND TABLE_NAME = ? AND IS_PRIMARY_KEY = 'TRUE' ORDER BY POSITION"
	partitionsSQL = "SELECT DISTINCT PART_ID FROM SYS.M_CS_TABLES " +
		"WHERE SCHEMA_NAME = ? AND TABLE_NAME = ? AND PART_ID > 0 ORDER BY PART_ID"
)

// describe reads a table's columns, key and partitions from the catalog.
func describe(ctx context.Context, db *sql.DB, location string, scrub func(error) error) (*table, error) {
	parts, err := splitName(location)
	if err != nil {
		return nil, err
	}
	var schema, name string
	if len(parts) == 2 {
		schema, name = parts[0], parts[1]
	} else {
		name = parts[0]
		if err := db.QueryRowContext(ctx, currentSchemaSQL).Scan(&schema); err != nil {
			return nil, fmt.Errorf("hana: reading the session's schema: %w", scrub(err))
		}
	}
	t := &table{name: quoteName([]string{schema, name}), byKey: map[string]*column{}}
	for _, q := range []string{tableColumnsSQL, viewColumnsSQL} {
		if err := t.readColumns(ctx, db, q, schema, name); err != nil {
			return nil, fmt.Errorf("hana: reading the columns of %s: %w", t.name, scrub(err))
		}
		if len(t.cols) > 0 {
			t.view = q == viewColumnsSQL
			break
		}
	}
	if len(t.cols) == 0 {
		return nil, fmt.Errorf("hana: there is no table or view %s", t.name)
	}
	if t.view {
		return t, nil
	}
	keys, err := strings1(ctx, db, primaryKeySQL, schema, name)
	if err != nil {
		return nil, fmt.Errorf("hana: reading the primary key of %s: %w", t.name, scrub(err))
	}
	for _, k := range keys {
		c := t.byKey[k]
		if c == nil {
			return nil, fmt.Errorf("hana: the primary key of %s names %q, which is not a column", t.name, k)
		}
		t.key = append(t.key, c)
	}
	// The partitions are a monitoring view; an account that may not read it
	// reads the table by key ranges instead, which is slower to plan and
	// gives the same rows.
	if ids, err := strings1(ctx, db, partitionsSQL, schema, name); err == nil && len(ids) > 1 {
		for _, id := range ids {
			n, err := strconv.Atoi(id)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("hana: partition %q of %s is not a number", id, t.name)
			}
			t.parts = append(t.parts, n)
		}
	}

	return t, nil
}

func (t *table) readColumns(ctx context.Context, db *sql.DB, q, schema, name string) error {
	rows, err := db.QueryContext(ctx, q, schema, name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var col, typ, nullable string
		var length, scale sql.NullInt64
		if err := rows.Scan(&col, &typ, &length, &scale, &nullable); err != nil {
			return err
		}
		typ = strings.ToUpper(strings.TrimSpace(typ))
		ct, err := v2Type(typ, length.Int64, scale.Int64, length.Valid && scale.Valid)
		if err != nil {
			return fmt.Errorf("column %s: %w", col, err)
		}
		c := &column{Column: connectv2.Column{Name: col, Type: ct, NotNull: nullable == "FALSE"}, hana: typ}
		t.cols = append(t.cols, c)
		t.byKey[col] = c
	}

	return rows.Err()
}

// strings1 runs a query of one string column.
func strings1(ctx context.Context, db *sql.DB, q string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v any
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		switch x := v.(type) {
		case string:
			out = append(out, x)
		case []byte:
			out = append(out, string(x))
		case int64:
			out = append(out, strconv.FormatInt(x, 10))
		default:
			out = append(out, fmt.Sprint(x))
		}
	}

	return out, rows.Err()
}

// splitToken is a split's description, opaque to the platform: partitions
// to read, and a range of the first key column, lo inclusive and hi
// exclusive, each null for unbounded.
type splitToken struct {
	Parts []int           `json:"parts,omitempty"`
	Lo    connectv2.Value `json:"lo"`
	Hi    connectv2.Value `json:"hi"`
}

func plan(ctx context.Context, cfg connect.Config, req connectv2.ReadRequest) (connectv2.Plan, error) {
	if err := ctx.Err(); err != nil {
		return connectv2.Plan{}, err
	}
	o, err := parseOptions(cfg)
	if err != nil {
		return connectv2.Plan{}, err
	}
	p := connectv2.Plan{Applied: make([]bool, len(req.Filter)), Consistency: connectv2.ConsistencyBestEffort,
		Transport: o.planTransport()}
	if req.Consistency == connectv2.ConsistencySnapshot || req.Snapshot != "" {
		return p, errors.New("hana: a snapshot read is not available: each split and each resume is its own " +
			"statement, read at its own moment (best_effort)")
	}
	if o.query != "" {
		// A query is run as written: its schema is learned by running it,
		// nothing is pushed into it, and it is one split.
		if o.watermark != "" {
			return p, errors.New("hana: options.watermark needs a table; a query names none")
		}
		p.Splits = []connectv2.Split{{ID: "query"}}
		return p, nil
	}
	db, password, err := openDB(ctx, cfg, o)
	if err != nil {
		return p, err
	}
	defer db.Close()
	scrubPw := func(err error) error { return scrub(err, password) }
	t, err := describe(ctx, db, cfg.Location, scrubPw)
	if err != nil {
		return p, err
	}
	full := t.schema()
	out, err := t.project(req.Columns)
	if err != nil {
		return p, err
	}
	p.Schema.Columns = make([]connectv2.Column, len(out))
	for i, c := range out {
		p.Schema.Columns[i] = c.Column
	}
	for i, f := range req.Filter {
		if err := f.Check(full); err != nil {
			return p, fmt.Errorf("hana: %w", err)
		}
		_, _, p.Applied[i] = translate(f, t.byKey)
	}
	if o.watermark != "" {
		c := t.byKey[o.watermark]
		switch {
		case c == nil:
			return p, fmt.Errorf("hana: options.watermark names %q, which is not a column of %s", o.watermark, t.name)
		case !c.NotNull:
			return p, fmt.Errorf("hana: options.watermark %q is nullable; a watermark must be NOT NULL, or a "+
				"row with no value is never read incrementally", o.watermark)
		case c.Type.Kind == connectv2.KindBool:
			return p, fmt.Errorf("hana: options.watermark %q is a BOOLEAN", o.watermark)
		}
		if p.Schema.Index(o.watermark) >= 0 {
			p.Watermark = o.watermark
		}
	}
	p.Splits, err = splits(ctx, db, t, o, req.MaxSplits, scrubPw)

	return p, err
}

// splits divides a table read: by partitions when it has them, else by
// ranges of its first key column, else not at all.
func splits(ctx context.Context, db *sql.DB, t *table, o options, most int, scrub func(error) error) ([]connectv2.Split, error) {
	one := []connectv2.Split{{ID: "all", Token: []byte("{}")}}
	if most == 0 || most > maxSplits {
		most = maxSplits
	}
	if most == 1 || t.view {
		return one, nil
	}
	if len(t.parts) > 1 {
		groups := min(most, len(t.parts))
		out := make([]connectv2.Split, 0, groups)
		for g := 0; g < groups; g++ {
			parts := t.parts[g*len(t.parts)/groups : (g+1)*len(t.parts)/groups]
			tok, _ := json.Marshal(splitToken{Parts: parts})
			ids := make([]string, len(parts))
			for i, n := range parts {
				ids[i] = strconv.Itoa(n)
			}
			out = append(out, connectv2.Split{ID: "partitions-" + strings.Join(ids, "-"), Token: tok})
		}
		return out, nil
	}
	if len(t.key) == 0 || !orderable(t.key[0]) {
		return one, nil
	}
	var count int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+t.name).Scan(&count); err != nil { // nosemgrep: go.lang.security.audit.sqli.gosql-sqli.gosql-sqli, go.lang.security.audit.database.string-formatted-query.string-formatted-query -- t.name is built by quoteName, which doubles every quote
		return nil, fmt.Errorf("hana: counting %s: %w", t.name, scrub(err))
	}
	n := int((count + int64(o.splitRows) - 1) / int64(o.splitRows))
	n = min(n, most)
	if n <= 1 {
		return one, nil
	}
	// The first row of each of n equal tiles in key order is where a split
	// starts. n is this connector's own integer; nothing from a request is
	// written into the statement.
	k := quoteIdent(t.key[0].Name)
	q := "SELECT MIN(" + k + ") FROM (SELECT " + k + ", NTILE(" + strconv.Itoa(n) + ") OVER (ORDER BY " + k + // #nosec G202 -- k and t.name are quoted by quoteIdent/quoteName; n is this connector's own int // nosemgrep: go.lang.security.audit.database.string-formatted-query.string-formatted-query -- k is quoteIdent of the key column, t.name is quoteName, n is strconv.Itoa of an int
		") AS ARTIO_TILE FROM " + t.name + ") GROUP BY ARTIO_TILE ORDER BY 1"
	rows, err := db.QueryContext(ctx, q) // nosemgrep: go.lang.security.audit.sqli.gosql-sqli.gosql-sqli -- q is built above from quoted identifiers and an int
	if err != nil {
		return nil, fmt.Errorf("hana: sampling the key of %s: %w", t.name, scrub(err))
	}
	defer rows.Close()
	var bounds []connectv2.Value
	var raw any
	for rows.Next() {
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("hana: sampling the key of %s: %w", t.name, scrub(err))
		}
		v, err := cellValue(t.key[0], raw)
		if err != nil {
			return nil, fmt.Errorf("hana: sampling the key of %s: %w", t.name, err)
		}
		bounds = append(bounds, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("hana: sampling the key of %s: %w", t.name, scrub(err))
	}
	if len(bounds) > 0 {
		bounds = bounds[1:] // the first tile starts at the beginning
	}
	if len(bounds) == 0 {
		return one, nil
	}
	out := make([]connectv2.Split, 0, len(bounds)+1)
	for i := 0; i <= len(bounds); i++ {
		var tok splitToken
		if i > 0 {
			tok.Lo = bounds[i-1]
		}
		if i < len(bounds) {
			tok.Hi = bounds[i]
		}
		b, err := json.Marshal(tok)
		if err != nil {
			return nil, fmt.Errorf("hana: a key of %s: %w", t.name, err)
		}
		out = append(out, connectv2.Split{ID: fmt.Sprintf("range-%d-of-%d", i+1, len(bounds)+1), Token: b})
	}

	return out, nil
}

// cellValue converts one value of col to a connectv2.Value.
func cellValue(col *column, raw any) (connectv2.Value, error) {
	s := connectv2.Schema{Columns: []connectv2.Column{{Name: col.Name, Type: col.Type}}}
	b := connectv2.NewBatch(s, 1)
	c := *col
	c.NotNull = false
	var buf []byte
	if err := appendCell(&b.Columns[0], 0, &c, raw, &buf); err != nil {
		return connectv2.Value{}, err
	}
	b.Rows = 1

	return b.Value(col.Type, 0, 0), nil
}

// readValues decodes a list of key values a token carries, checking each
// against its column so that a token cannot bind a value of another type.
func readValues(data []byte, cols []*column) ([]connectv2.Value, error) {
	var vals []connectv2.Value
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&vals); err != nil || len(vals) != len(cols) {
		return nil, errors.New("not a key of this table")
	}
	for i, v := range vals {
		if err := checkLiteral(v, cols[i]); err != nil {
			return nil, err
		}
	}

	return vals, nil
}

func checkLiteral(v connectv2.Value, col *column) error {
	s := connectv2.Schema{Columns: []connectv2.Column{col.Column}}
	if err := connectv2.Eq(col.Name, v).Check(s); err != nil {
		return err
	}
	if !pushable(col, connectv2.OpGe, []connectv2.Value{v}) && !orderable(col) {
		return fmt.Errorf("%s cannot bound a range", col.Name)
	}

	return nil
}

func openV2(ctx context.Context, cfg connect.Config, req connectv2.OpenRequest) (connectv2.Source, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o, err := parseOptions(cfg)
	if err != nil {
		return nil, err
	}
	if o.query != "" {
		return openQuery(ctx, cfg, o, req)
	}
	var tok splitToken
	if len(req.Split.Token) > 0 {
		dec := json.NewDecoder(bytes.NewReader(req.Split.Token))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&tok); err != nil {
			return nil, fmt.Errorf("hana: split %q is not one a plan of this connector gave", req.Split.ID)
		}
	}
	for _, p := range tok.Parts {
		if p < 1 {
			return nil, fmt.Errorf("hana: split %q names partition %d", req.Split.ID, p)
		}
	}
	db, password, err := openDB(ctx, cfg, o)
	if err != nil {
		return nil, err
	}
	scrubPw := func(err error) error { return scrub(err, password) }
	fail := func(err error) (connectv2.Source, error) {
		_ = db.Close()
		return nil, err
	}
	t, err := describe(ctx, db, cfg.Location, scrubPw)
	if err != nil {
		return fail(err)
	}
	out, err := t.project(req.Read.Columns)
	if err != nil {
		return fail(err)
	}
	full := t.schema()
	var w where
	for _, f := range req.Read.Filter {
		if err := f.Check(full); err != nil {
			return fail(fmt.Errorf("hana: %w", err))
		}
		if s, args, ok := translate(f, t.byKey); ok {
			w.add(s, args...)
		}
	}
	for _, bound := range []struct {
		v  connectv2.Value
		op string
	}{{tok.Lo, " >= "}, {tok.Hi, " < "}} {
		if bound.v.IsNull() {
			continue
		}
		if len(t.key) == 0 {
			return fail(fmt.Errorf("hana: split %q ranges over a key %s does not have", req.Split.ID, t.name))
		}
		if err := checkLiteral(bound.v, t.key[0]); err != nil {
			return fail(fmt.Errorf("hana: split %q: %w", req.Split.ID, err))
		}
		p, a := param(t.key[0], bound.v)
		w.add("("+quoteIdent(t.key[0].Name)+bound.op+p+")", a)
	}
	resumable := t.resumable(o)
	if req.Resume != nil {
		if !resumable {
			return fail(fmt.Errorf("hana: %s cannot be resumed: it has no primary key of a type that can bound one", t.name))
		}
		vals, err := readValues(req.Resume, t.key)
		if err != nil {
			return fail(fmt.Errorf("hana: resume token for split %q: %w", req.Split.ID, err))
		}
		s, args := after(t.key, vals)
		w.add(s, args...)
	}
	// The key is read with the row when a token needs it, whether or not it
	// was asked for; out names what the caller sees.
	read := append([]*column(nil), out...)
	keyAt := make([]int, 0, len(t.key))
	if resumable {
		for _, k := range t.key {
			at := -1
			for i, c := range read {
				if c == k {
					at = i
					break
				}
			}
			if at < 0 {
				at = len(read)
				read = append(read, k)
			}
			keyAt = append(keyAt, at)
		}
	}
	q := "SELECT " + quotedList(read) + " FROM " + fromClause(t.name, tok.Parts) + w.sql() // #nosec G202 -- columns and table are quoted by quotedList/quoteName, partitions are ints, and the WHERE values are bound as arguments
	if resumable {
		q += " ORDER BY " + quotedList(t.key)
	}
	rows, err := db.QueryContext(ctx, q, w.args...)
	if err != nil {
		return fail(fmt.Errorf("hana: reading %s: %w", t.name, scrubPw(err)))
	}
	s := newSource(ctx, db, rows, password, t.name, read, len(out))
	if resumable {
		s.keyAt = keyAt
	}

	return s, nil
}

// openQuery runs options.query as written. Projection is done here, on the
// rows it returns.
func openQuery(ctx context.Context, cfg connect.Config, o options, req connectv2.OpenRequest) (connectv2.Source, error) {
	if req.Resume != nil {
		return nil, errors.New("hana: a query read cannot be resumed; read it again from the start")
	}
	db, password, err := openDB(ctx, cfg, o)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, o.query)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("hana: %s: %w", describeTarget(cfg), scrub(err, password))
	}
	fail := func(err error) (connectv2.Source, error) {
		_ = rows.Close()
		_ = db.Close()
		return nil, err
	}
	names, err := rows.Columns()
	if err != nil {
		return fail(fmt.Errorf("hana: reading the result shape: %w", scrub(err, password)))
	}
	if len(names) == 0 {
		return fail(fmt.Errorf("hana: %s returned no columns", describeTarget(cfg)))
	}
	types, err := rows.ColumnTypes()
	if err != nil || len(types) != len(names) {
		return fail(errors.New("hana: the driver did not describe the query's columns"))
	}
	cols := make([]*column, len(names))
	seen := map[string]bool{}
	for i, ct := range types {
		if seen[names[i]] {
			return fail(fmt.Errorf("hana: the query returns two columns named %q; give one an alias", names[i]))
		}
		seen[names[i]] = true
		hana := strings.ToUpper(ct.DatabaseTypeName())
		prec, scale, ok := ct.DecimalSize()
		t, err := v2Type(hana, prec, scale, ok)
		if err != nil {
			return fail(fmt.Errorf("hana: column %s: %w", names[i], err))
		}
		cols[i] = &column{Column: connectv2.Column{Name: names[i], Type: t}, hana: hana}
	}
	tbl := &table{cols: cols, byKey: map[string]*column{}}
	for _, c := range cols {
		tbl.byKey[c.Name] = c
	}
	out, err := tbl.project(req.Read.Columns)
	if err != nil {
		return fail(err)
	}
	s := newSource(ctx, db, rows, password, describeTarget(cfg), cols, len(cols))
	if req.Read.Columns != nil {
		s.pick = make([]int, len(out))
		for i, c := range out {
			for j, d := range cols {
				if c == d {
					s.pick[i] = j
				}
			}
		}
	}

	return s, nil
}

// source reads one split. Rows are scanned into read; the first shown of
// them are the caller's columns, the rest (the key, when it was not asked
// for) only make resume tokens. pick, for a query read, chooses the caller's
// columns from read.
type source struct {
	ctx      context.Context
	db       *sql.DB
	rows     *sql.Rows
	what     string
	password string // only to scrub errors; dropped at Close

	read    []*column
	schema  connectv2.Schema // the caller's
	shown   int
	pick    []int
	keyAt   []int // positions in read of the key, when resumable
	batch   *connectv2.Batch
	out     connectv2.Batch
	holders []any
	scan    []any
	lobBuf  []byte

	err     error
	pending error // a failure after some rows of a batch: returned on the next call
	done    bool
	closed  bool
}

func newSource(ctx context.Context, db *sql.DB, rows *sql.Rows, password, what string, read []*column, shown int) *source {
	s := &source{ctx: ctx, db: db, rows: rows, password: password, what: what, read: read, shown: shown,
		holders: make([]any, len(read)), scan: make([]any, len(read))}
	all := connectv2.Schema{Columns: make([]connectv2.Column, len(read))}
	for i, c := range read {
		all.Columns[i] = c.Column
		s.scan[i] = &s.holders[i]
	}
	s.batch = connectv2.NewBatch(all, 0)
	s.schema = connectv2.Schema{Columns: append([]connectv2.Column(nil), all.Columns[:shown]...)}

	return s
}

func (s *source) Schema() connectv2.Schema {
	if s.pick != nil {
		out := connectv2.Schema{Columns: make([]connectv2.Column, len(s.pick))}
		for i, j := range s.pick {
			out.Columns[i] = s.read[j].Column
		}
		return out
	}

	return s.schema
}

// failed ends the read with err. Rows already in the batch are handed over
// first, and err on the next call: a platform sees every row the server sent
// before it failed, as a v1 reader of this connector did.
func (s *source) failed(err error) (*connectv2.Batch, error) {
	if s.batch.Rows > 0 && s.pending == nil {
		// A row that failed half converted is not part of the batch.
		for i := range s.batch.Columns {
			truncate(&s.batch.Columns[i], s.batch.Rows)
		}
		s.pending = err
		return s.finish()
	}
	s.err = err
	return nil, err
}

func (s *source) NextBatch(max int) (*connectv2.Batch, error) {
	switch {
	case s.closed:
		return nil, errors.New("hana: NextBatch after Close")
	case s.err != nil:
		return nil, s.err
	case s.pending != nil:
		s.err = s.pending
		return nil, s.err
	case s.done:
		return nil, io.EOF
	}
	if max < 1 {
		max = 1
	}
	b := s.batch
	b.Reset()
	for b.Rows < max {
		// Checked here as well as by database/sql, which notices a cancelled
		// context on its own goroutine and may still hand over a buffered
		// row first; the contract says the next call fails.
		if err := s.ctx.Err(); err != nil {
			return s.failed(fmt.Errorf("hana: reading rows: %w", err))
		}
		if !s.rows.Next() {
			if err := s.rows.Err(); err != nil {
				return s.failed(fmt.Errorf("hana: reading rows: %w", scrub(err, s.password)))
			}
			if err := s.ctx.Err(); err != nil {
				return s.failed(fmt.Errorf("hana: reading rows: %w", err))
			}
			s.done = true
			break
		}
		for i := range s.holders {
			s.holders[i] = nil
		}
		if err := s.rows.Scan(s.scan...); err != nil {
			return s.failed(fmt.Errorf("hana: scanning a row: %w", scrub(err, s.password)))
		}
		for i, v := range s.holders {
			if err := appendCell(&b.Columns[i], b.Rows, s.read[i], v, &s.lobBuf); err != nil {
				return s.failed(fmt.Errorf("hana: %s, column %s: %w", s.what, s.read[i].Name, err))
			}
		}
		b.Rows++
	}
	if b.Rows == 0 {
		return nil, io.EOF
	}

	return s.finish()
}

func truncate(v *connectv2.Vector, n int) {
	if len(v.Valid) > n {
		v.Valid = v.Valid[:n]
	}
	v.Bools, v.Ints, v.Floats = v.Bools[:min(len(v.Bools), n)], v.Ints[:min(len(v.Ints), n)], v.Floats[:min(len(v.Floats), n)]
	v.Strs, v.Bytes, v.Times = v.Strs[:min(len(v.Strs), n)], v.Bytes[:min(len(v.Bytes), n)], v.Times[:min(len(v.Times), n)]
}

// finish hands over the batch read so far.
func (s *source) finish() (*connectv2.Batch, error) {
	b := s.batch
	out := &s.out
	out.Rows, out.Resume = b.Rows, nil
	out.Columns = out.Columns[:0]
	if s.pick != nil {
		for _, j := range s.pick {
			out.Columns = append(out.Columns, b.Columns[j])
		}
	} else {
		out.Columns = append(out.Columns, b.Columns[:s.shown]...)
	}
	if s.keyAt != nil {
		key := make([]connectv2.Value, len(s.keyAt))
		for i, at := range s.keyAt {
			key[i] = b.Value(s.read[at].Type, at, b.Rows-1)
		}
		tok, err := json.Marshal(key)
		if err != nil {
			return s.failed(fmt.Errorf("hana: a resume token: %w", err))
		}
		out.Resume = tok
	}

	return out, nil
}

// Close releases the rows and the session, and is safe twice and after the
// end because a platform closes on the error path as well as the happy one.
func (s *source) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	// The rows error is deliberately dropped: a closed result set that was
	// already drained reports the drain, and the caller has had that once.
	_ = s.rows.Close()
	err := scrub(s.db.Close(), s.password)
	s.password = ""
	if err != nil {
		return fmt.Errorf("hana: closing the session: %w", err)
	}

	return nil
}
