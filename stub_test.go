// SPDX-License-Identifier: Apache-2.0

package hana

// A scripted database/sql driver, so the conformance suite can run against
// this connector without a HANA instance.
//
// It is not a HANA emulator and does not pretend to be. What it exercises is
// everything between database/sql and the contract: NULL becoming absent,
// value formatting, sticky EOF, double Close, cancellation. The part it
// cannot reach — the wire protocol, go-hdb's own connector, HANA's type names — is
// covered by the live test in live_test.go, which needs a server.
//
// It hands back go-hdb's OWN types rather than the ones the documentation
// describes, and that distinction is not pedantry. The first version returned
// *big.Rat for a DECIMAL because that is what a Decimal is said to be. go-hdb
// returns `type Decimal big.Rat`, a named type inheriting none of big.Rat's
// methods, and the connector rendered it as "{{false [2469]} {false [2]}}" —
// every amount in an SAP system reaching the warehouse as struct internals,
// looking like data, with every test green. A stub modelled on the
// documentation tests the documentation.

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"math/big"
	"net/url"
	"strings"
	"sync"
	"time"

	hdb "github.com/SAP/go-hdb/driver"
)

type script struct {
	cols   []string
	kinds  []string
	scales []int64 // declared decimal places; nil means the driver does not say
	rows   [][]driver.Value
	err    error // returned mid-stream, after the rows above
}

var (
	scriptsMu sync.Mutex
	scripts   = map[string]script{}
	lastArgs  = map[string][]any{}
	opened    int
	closed    int
)

// argsOf is what the last run of query was bound to.
func argsOf(query string) []any {
	scriptsMu.Lock()
	defer scriptsMu.Unlock()

	return lastArgs[query]
}

func setScript(query string, s script) {
	scriptsMu.Lock()
	defer scriptsMu.Unlock()
	scripts[query] = s
}

func connCounts() (int, int) {
	scriptsMu.Lock()
	defer scriptsMu.Unlock()

	return opened, closed
}

// stubConnector is what newConnector returns under test: the seam is a
// driver.Connector, as go-hdb's is, so the password reaches it the same way.
type stubConnector struct {
	o        options
	password string
}

func (c stubConnector) Driver() driver.Driver { return stubDriver{} }

func (c stubConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scriptsMu.Lock()
	opened++
	scriptsMu.Unlock()
	if strings.Contains(c.o.host, "refuse-me") {
		// Deliberately echoes the password, as written and as a URL carries
		// it, which is what a careless driver does and what scrub exists to
		// survive.
		u := url.URL{Scheme: "hdb", User: url.UserPassword(c.o.user, c.password), Host: c.o.host}
		return nil, errors.New("stub: refusing " + c.password + " via " + u.String())
	}

	return &stubConn{}, nil
}

type stubDriver struct{}

func (stubDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("stub: use the connector")
}

type stubConn struct{}

func (c *stubConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *stubConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (c *stubConn) Close() error {
	scriptsMu.Lock()
	closed++
	scriptsMu.Unlock()

	return nil
}

func (c *stubConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scriptsMu.Lock()
	s, ok := scripts[q]
	bound := make([]any, len(args))
	for i, a := range args {
		bound[i] = a.Value
	}
	lastArgs[q] = bound
	scriptsMu.Unlock()
	if !ok {
		rows, err := fakeQuery(q, bound)
		if err != nil {
			return nil, err
		}
		return rows, nil
	}

	return &stubRows{s: s}, nil
}

type stubRows struct {
	s stubRowsScript
	i int
}

type stubRowsScript = script

func (r *stubRows) Columns() []string { return r.s.cols }
func (r *stubRows) Close() error      { return nil }

func (r *stubRows) Next(dest []driver.Value) error {
	if r.i >= len(r.s.rows) {
		if r.s.err != nil {
			return r.s.err
		}

		return io.EOF
	}
	copy(dest, r.s.rows[r.i])
	r.i++

	return nil
}

// ColumnTypeDatabaseTypeName is what lets the connector format a DATE
// differently from a TIMESTAMP, so the stub has to answer it.
func (r *stubRows) ColumnTypeDatabaseTypeName(i int) string {
	if i < len(r.s.kinds) {
		return r.s.kinds[i]
	}

	return ""
}

// ColumnTypePrecisionScale is how a driver reports DECIMAL(p,s). Scripts that
// leave scales nil model a driver that declines to answer, which is the path
// where the connector has to fall back to the value.
func (r *stubRows) ColumnTypePrecisionScale(i int) (int64, int64, bool) {
	if r.s.scales == nil || i >= len(r.s.scales) || r.s.scales[i] < 0 {
		return 0, 0, false
	}

	return 38, r.s.scales[i], true
}

func init() {
	newConnector = func(o options, password string) (driver.Connector, error) {
		return stubConnector{o: o, password: password}, nil
	}
}

// Values the stub can hand back, matching what go-hdb produces.
var someTime = time.Date(2026, 9, 11, 14, 30, 5, 123456700, time.UTC)

// newRat produces what go-hdb actually puts in a driver.Value for a DECIMAL:
// its own hdb.Decimal, not a *big.Rat.
func newRat(num, den int64) driver.Value {
	d := hdb.Decimal(*big.NewRat(num, den))

	return &d
}
