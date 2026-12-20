#!/bin/sh
# Everything artio-hana claims without a server, checked in one command.
#
#   ci/check.sh
#
# Contract conformance against the scripted driver, value formatting,
# identifier quoting, credential scrubbing, and a dependency graph a
# vulnerability database has nothing against. GOVULNCHECK=skip leaves the
# last out, for a machine with no network.
set -eu

root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
cd "$root"

# A replace is how this module is developed beside artio-connect, and is
# never what is published: a released go.mod that points at ../artio-connect
# does not build for anyone else. Fatal in CI, a reminder elsewhere.
if grep -q '^replace' go.mod; then
	if [ -n "${CI:-}" ]; then
		echo "go.mod has a replace directive; RELEASE.md says how it is dropped" >&2
		exit 1
	fi
	echo "note: go.mod has a development replace (see RELEASE.md)"
fi

unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
	echo "gofmt would rewrite:" >&2
	echo "$unformatted" >&2
	exit 1
fi
go vet ./...
go build ./...
go test ./... -race -count=1 -timeout=300s
go mod verify
if [ "${GOVULNCHECK:-}" != skip ]; then
	go run "golang.org/x/vuln/cmd/govulncheck@${GOVULNCHECK_VERSION:-latest}" ./...
fi

cat <<'GAPS'

== passed. what this gate does not cover:

  - A real HANA. Everything above runs against a scripted database/sql
    driver. live_test.go runs the same suite over the wire and is skipped
    unless ARTIO_HANA_HOST, ARTIO_HANA_USER and ARTIO_HANA_PASSWORD are set;
    testdata/hana-express starts one (amd64 only).
  - S/4HANA. The live tests have been run against HANA express 2.0, not a
    production SAP system with its own types, sizes and privileges.
GAPS
