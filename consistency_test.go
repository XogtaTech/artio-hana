// SPDX-License-Identifier: Apache-2.0

package hana

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/xogtatech/artio-connect/connectv2"
)

// The conformance suite's consistency case: ARTIO.LEDGER, split by key
// ranges, changes — a row updated, a row inserted, from two goroutines at
// once — while every split is open and part-read. HANA reads each split in
// its own statement, so the connector is best effort: it must be refused a
// snapshot before it is asked, plan best_effort, and a read after the change
// must see it.
func TestConsistencyIsBestEffortAndSaysSo(t *testing.T) {
	before := people(0)
	addFakeTable("ARTIO", "LEDGER", before)
	after := people(0)
	name := after.schema().Index("NAME")
	updated := append([]connectv2.Value(nil), after.rows[1]...)
	updated[name] = connectv2.StringValue("updated")
	inserted := append([]connectv2.Value(nil), after.rows[0]...)
	inserted[0] = connectv2.Int64Value(1000)
	after.rows[1] = updated
	after.rows = append(after.rows, inserted)

	apply := func(context.Context) error {
		var wg sync.WaitGroup
		for _, change := range []func(rows [][]connectv2.Value) [][]connectv2.Value{
			func(rows [][]connectv2.Value) [][]connectv2.Value { rows[1] = updated; return rows },
			func(rows [][]connectv2.Value) [][]connectv2.Value { return append(rows, inserted) },
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				fakeMu.Lock()
				defer fakeMu.Unlock()
				t := fakeTables["ARTIO.LEDGER"]
				t.rows = change(append([][]connectv2.Value(nil), t.rows...))
			}()
		}
		wg.Wait()
		return nil
	}
	f := connectv2.Fixture{
		Name:   "ARTIO.LEDGER, changing",
		Config: tableCfg("ARTIO.LEDGER", map[string]string{"split_rows": "2"}),
		Schema: peopleSchema,
		Want:   textRows(t, before),
		Change: &connectv2.Change{Apply: apply, After: textRows(t, after)},
	}
	connectv2.VerifyRegistration(t, "hana", f)
}

// Asked for a snapshot directly — as a connector program is, over the
// process protocol — the plan refuses, and says why.
func TestPlanRefusesASnapshot(t *testing.T) {
	addFakeTable("ARTIO", "PEOPLE", people(0))
	for _, req := range []connectv2.ReadRequest{
		{Consistency: connectv2.ConsistencySnapshot},
		{Consistency: connectv2.ConsistencySnapshot, Snapshot: "1"},
	} {
		_, err := plan(context.Background(), tableCfg("ARTIO.PEOPLE", nil), req)
		if err == nil || !strings.Contains(err.Error(), "best_effort") {
			t.Errorf("plan(%+v): %v", req, err)
		}
	}
	p, err := plan(context.Background(), tableCfg("ARTIO.PEOPLE", nil), connectv2.ReadRequest{})
	if err != nil || p.Consistency != connectv2.ConsistencyBestEffort || p.Snapshot != "" {
		t.Errorf("a table read: %v %q %q", err, p.Consistency, p.Snapshot)
	}
	p, err = plan(context.Background(), cfg("SELECT 1 FROM DUMMY", nil), connectv2.ReadRequest{})
	if err != nil || p.Consistency != connectv2.ConsistencyBestEffort {
		t.Errorf("a query read: %v %q", err, p.Consistency)
	}
}
