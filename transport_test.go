// SPDX-License-Identifier: Apache-2.0

package hana

import (
	"context"
	"strings"
	"testing"

	connect "github.com/xogtatech/artio-connect"
	"github.com/xogtatech/artio-connect/connectv2"
)

// tls_skip_verify is the customer's choice for its own HANA, so it is
// allowed — and, since a session without verification is one an attacker on
// the path can read, it is warned on every session, naming the host, the
// setting and the transport, and reported by Transport. Before, it was
// silent. Verified TLS warns nothing.
func TestSkipVerifyIsWarnedAndReported(t *testing.T) {
	var warned []string
	old := warn
	warn = func(msg string) { warned = append(warned, msg) }
	t.Cleanup(func() { warn = old })

	for _, tc := range []struct {
		skip      string
		transport string
		warning   string
		by        []string
	}{
		{"true", TransportUnverified, "TLS to hana.example:30015 without verifying the server's certificate " +
			"(options.tls_skip_verify); transport=" + TransportUnverified, []string{"options.tls_skip_verify"}},
		{"TRUE", TransportUnverified, "transport=" + TransportUnverified, []string{"options.tls_skip_verify"}},
		{"false", TransportVerified, "", nil},
		{"", TransportVerified, "", nil},
	} {
		warned = nil
		cfg := connect.Config{
			Options:    map[string]string{"host": "hana.example:30015", "user": "U", "tls_skip_verify": tc.skip},
			Credential: func(context.Context) (string, error) { return "pw", nil },
		}
		o, err := parseOptions(cfg)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 { // every session, not only the first
			db, _, err := openDB(context.Background(), cfg, o)
			if err != nil {
				t.Fatal(err)
			}
			_ = db.Close()
		}
		if tc.warning == "" && len(warned) != 0 {
			t.Errorf("tls_skip_verify %q: warnings %q", tc.skip, warned)
		}
		if tc.warning != "" && (len(warned) != 2 || !strings.Contains(warned[0], tc.warning) || warned[0] != warned[1]) {
			t.Errorf("tls_skip_verify %q: warnings %q, want two with %q", tc.skip, warned, tc.warning)
		}
		tr, by, err := Transport(cfg)
		if err != nil || tr != tc.transport || strings.Join(by, ",") != strings.Join(tc.by, ",") {
			t.Errorf("tls_skip_verify %q: Transport = %q %q %v", tc.skip, tr, by, err)
		}
	}
	// A malformed value is refused, never read as either.
	if _, _, err := Transport(connect.Config{Options: map[string]string{"host": "h:1", "user": "U", "tls_skip_verify": "yes"}}); err == nil ||
		!strings.Contains(err.Error(), `options.tls_skip_verify is "yes"`) {
		t.Errorf("tls_skip_verify yes: %v", err)
	}
}

// Every plan reports the transport through the contract — the value and
// setting Transport gives, and a note naming the host — so a platform
// records it with the read rather than finding it only in the log.
func TestPlanReportsTheTransport(t *testing.T) {
	for _, tc := range []struct {
		skip, transport, by, note string
	}{
		{"true", TransportUnverified, "options.tls_skip_verify", "TLS to hana.example:30015 without verifying"},
		{"false", TransportVerified, "", "TLS to hana.example:30015 with the server's certificate verified"},
		{"", TransportVerified, "", "TLS to hana.example:30015 with the server's certificate verified"},
	} {
		cfg := connect.Config{Kind: "hana", Options: map[string]string{"host": "hana.example:30015", "user": "U",
			"query": "SELECT 1 FROM DUMMY", "tls_skip_verify": tc.skip}}
		read, err := connectv2.Prepare(context.Background(), registration, cfg, connectv2.ReadRequest{})
		if err != nil {
			t.Fatal(err)
		}
		got := read.Plan.ReportedTransport()
		if got.Value != tc.transport || strings.Join(got.Settings, ",") != tc.by || !strings.Contains(got.Note, tc.note) {
			t.Errorf("tls_skip_verify %q: the plan reports %+v", tc.skip, got)
		}
		if got.Verified() != (tc.transport == TransportVerified) {
			t.Errorf("tls_skip_verify %q: Verified() = %v", tc.skip, got.Verified())
		}
		tr, by, _ := Transport(cfg)
		if tr != got.Value || strings.Join(by, ",") != tc.by {
			t.Errorf("tls_skip_verify %q: Transport %q %q disagrees with the plan's %+v", tc.skip, tr, by, got)
		}
	}
}
