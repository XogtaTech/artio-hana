// SPDX-License-Identifier: Apache-2.0

package hana

import (
	"context"
	"database/sql/driver"
	"reflect"
	"strings"
	"testing"

	connect "github.com/xogtatech/artio-connect"
)

func discoveryCfg(opts map[string]string) connect.Config {
	o := map[string]string{"host": "hana.example:30015", "user": "ARTIO"}
	for k, v := range opts {
		o[k] = v
	}
	return connect.Config{Kind: "hana", Options: o,
		Credential: func(context.Context) (string, error) { return "s3cr3t@/pass", nil }}
}

// HANA's own schemas are left out by the server, not after the rows have
// crossed the network: the listing asks for what a person could onboard.
func TestTablesAsksTheServerToLeaveOutHANAsOwnSchemas(t *testing.T) {
	q := tablesSQL(connect.KindTable, false)
	for _, want := range []string{"IS_SYSTEM_TABLE = 'FALSE'", "'SYS'", "'_SYS'", "'SAP_'", "'XSSQLCC_'"} {
		if !strings.Contains(q, want) {
			t.Errorf("the listing does not exclude %s: %s", want, q)
		}
	}
	setScript(q, script{cols: []string{"SCHEMA_NAME", "TABLE_NAME"}, rows: [][]driver.Value{
		{"SALES", "ORDERS"}, {"SAPABAP1", "BKPF"},
	}})
	setScript(tablesSQL(connect.KindView, false), script{cols: []string{"SCHEMA_NAME", "VIEW_NAME"}, rows: [][]driver.Value{
		{"SALES", "OPEN_ORDERS"},
	}})
	got, err := Tables(context.Background(), discoveryCfg(nil), connect.TablesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	want := []connect.Table{
		{Schema: "SALES", Name: "ORDERS", Kind: connect.KindTable},
		{Schema: "SAPABAP1", Name: "BKPF", Kind: connect.KindTable},
		{Schema: "SALES", Name: "OPEN_ORDERS", Kind: connect.KindView},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tables:\n got %v\nwant %v", got, want)
	}
}

// One schema, bound as a parameter: any name is safe, including one a
// pattern of allowed characters would have refused.
func TestTablesOfOneSchemaBindsIt(t *testing.T) {
	q := tablesSQL(connect.KindTable, true)
	setScript(q, script{cols: []string{"SCHEMA_NAME", "TABLE_NAME"}, rows: [][]driver.Value{{"Mixed.Case", "T"}}})
	setScript(tablesSQL(connect.KindView, true), script{cols: []string{"SCHEMA_NAME", "VIEW_NAME"}})
	got, err := Tables(context.Background(), discoveryCfg(nil), connect.TablesRequest{Schema: "Mixed.Case"})
	if err != nil || len(got) != 1 || got[0].Name != "T" {
		t.Fatalf("tables of one schema: %v %v", got, err)
	}
	if args := argsOf(q); !reflect.DeepEqual(args, []any{"Mixed.Case"}) {
		t.Errorf("the schema was bound as %v", args)
	}
}

func TestKeysInKeyOrderWithNotNull(t *testing.T) {
	setScript(keysSQL("SYS.CONSTRAINTS", "IS_PRIMARY_KEY = 'TRUE'", 0), script{cols: []string{"TABLE_NAME", "COLUMN_NAME"}, rows: [][]driver.Value{
		{"BKPF", "MANDT"}, {"BKPF", "BUKRS"}, {"BKPF", "BELNR"}, {"ORDERS", "ORDER_ID"},
	}})
	setScript(keysSQL("SYS.TABLE_COLUMNS", "IS_NULLABLE = 'FALSE'", 0), script{cols: []string{"TABLE_NAME", "COLUMN_NAME"}, rows: [][]driver.Value{
		{"BKPF", "MANDT"}, {"NOTE", "NOTE_ID"},
	}})
	got, err := Keys(context.Background(), discoveryCfg(nil), connect.KeysRequest{Schema: "SAPABAP1"})
	if err != nil {
		t.Fatal(err)
	}
	want := []connect.TableKeys{
		{Schema: "SAPABAP1", Name: "BKPF", PrimaryKey: []string{"MANDT", "BUKRS", "BELNR"}, NotNull: []string{"MANDT"}},
		{Schema: "SAPABAP1", Name: "ORDERS", PrimaryKey: []string{"ORDER_ID"}},
		{Schema: "SAPABAP1", Name: "NOTE", NotNull: []string{"NOTE_ID"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("keys:\n got %+v\nwant %+v", got, want)
	}
}

// Asked for some tables, Keys asks the server for those only, every name a
// bind parameter.
func TestKeysForNamedTablesBindsThem(t *testing.T) {
	pk := keysSQL("SYS.CONSTRAINTS", "IS_PRIMARY_KEY = 'TRUE'", 2)
	if !strings.Contains(pk, "TABLE_NAME IN (?, ?)") {
		t.Fatalf("not narrowed to the tables: %s", pk)
	}
	setScript(pk, script{cols: []string{"TABLE_NAME", "COLUMN_NAME"}, rows: [][]driver.Value{{"/BIC/AZSALES00", "REQUEST"}}})
	setScript(keysSQL("SYS.TABLE_COLUMNS", "IS_NULLABLE = 'FALSE'", 2), script{cols: []string{"TABLE_NAME", "COLUMN_NAME"}})
	got, err := Keys(context.Background(), discoveryCfg(nil),
		connect.KeysRequest{Schema: "SAPABW", Tables: []string{"/BIC/AZSALES00", "Mixed"}})
	if err != nil || len(got) != 1 || got[0].Name != "/BIC/AZSALES00" {
		t.Fatalf("keys of named tables: %+v %v", got, err)
	}
	if args := argsOf(pk); !reflect.DeepEqual(args, []any{"SAPABW", "/BIC/AZSALES00", "Mixed"}) {
		t.Errorf("bound as %v", args)
	}
}

// The schema is a bind parameter, so the only schema refused is none.
func TestKeysRefusesOnlyAnEmptySchema(t *testing.T) {
	if _, err := Keys(context.Background(), discoveryCfg(nil), connect.KeysRequest{Schema: "  "}); err == nil || !strings.Contains(err.Error(), "needs a schema") {
		t.Fatalf("an empty schema: %v", err)
	}
	setScript(keysSQL("SYS.CONSTRAINTS", "IS_PRIMARY_KEY = 'TRUE'", 0), script{cols: []string{"TABLE_NAME", "COLUMN_NAME"}})
	setScript(keysSQL("SYS.TABLE_COLUMNS", "IS_NULLABLE = 'FALSE'", 0), script{cols: []string{"TABLE_NAME", "COLUMN_NAME"}})
	if _, err := Keys(context.Background(), discoveryCfg(nil), connect.KeysRequest{Schema: "X'; DROP"}); err != nil {
		t.Fatalf("an odd schema name, bound rather than interpolated, was refused: %v", err)
	}
}
