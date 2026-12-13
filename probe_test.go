// SPDX-License-Identifier: Apache-2.0

package hana

import (
	"math/big"
	"testing"

	hdb "github.com/SAP/go-hdb/driver"
)

// go-hdb's own types, put through the renderer.
//
// The test the scripted driver could not be at first: the stub was modelled
// on go-hdb's documentation, which calls a Decimal a big.Rat. go-hdb returns
// `type Decimal big.Rat` — a named type, which inherits none of big.Rat's
// methods — and before driver.Valuer was consulted this rendered as
// "{{false [2469]} {false [2]}}". Every amount in an SAP system would have
// arrived in the warehouse as struct internals, looking like data.
//
// A wrapper that holds a NULL is absent, exactly as a bare NULL is: rendering
// it as a present empty string turns every NULL DECIMAL into "".
func TestGoHdbsOwnTypesRenderAsNumbers(t *testing.T) {
	d := hdb.Decimal(*big.NewRat(123450, 100))

	for _, tc := range []struct {
		name    string
		in      any
		kind    string
		want    string
		present bool
	}{
		{"Decimal by value", d, "DECIMAL", "1234.50", true},
		{"Decimal by pointer", &d, "DECIMAL", "1234.50", true},
		{"NullDecimal that is set", hdb.NullDecimal{Decimal: &d, Valid: true}, "DECIMAL", "1234.50", true},
		{"NullDecimal that is not", hdb.NullDecimal{Valid: false}, "DECIMAL", "", false},
		{"NullBytes that is set", hdb.NullBytes{Bytes: []byte("abc"), Valid: true}, "NVARCHAR", "abc", true},
		{"NullBytes that is not", hdb.NullBytes{Valid: false}, "NVARCHAR", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, present, err := render(tc.in, tc.kind, 2)
			if err != nil {
				t.Fatalf("%T: %v", tc.in, err)
			}
			if got != tc.want || present != tc.present {
				t.Errorf("%T: got %q present=%v, want %q present=%v", tc.in, got, present, tc.want, tc.present)
			}
		})
	}
}

// A type nobody anticipated must be refused, not rendered. Silently writing a
// Go struct's fields into a warehouse is the failure this whole exercise
// found, and the fallback that allowed it is gone.
func TestAnUnknownTypeIsRefusedRatherThanPrinted(t *testing.T) {
	type somethingNew struct{ A, B int }
	got, _, err := render(somethingNew{1, 2}, "NVARCHAR", -1)
	if err == nil {
		t.Fatalf("an unrecognised type was rendered as %q", got)
	}
	if got != "" {
		t.Errorf("a refused value still produced %q", got)
	}
}
