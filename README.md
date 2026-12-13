# artio-hana

Reads SAP HANA tables and queries through the published connector contract.

```sh
go get github.com/xogtatech/artio-hana@v0.1.0
```

```go
import _ "github.com/xogtatech/artio-hana"   // registers itself as "hana"
```

A connector for [artio-connect](https://github.com/xogtatech/artio-connect): a
platform built with it reads HANA as it reads any other connector's source.

> **SAP's terms for HANA access.** This connector talks to HANA through
> [go-hdb](https://github.com/SAP/go-hdb) (Apache-2.0). go-hdb's
> [`REUSE.toml`](https://github.com/SAP/go-hdb/blob/v1.18.4/REUSE.toml) states
> that its API calls to SAP products are not licensed under that open-source
> licence: with a valid licence agreement with SAP they are governed by that
> agreement, and without one *"you may only make use of any API Calls in this
> project for that SAP External Product for your internal, non-productive and
> non-commercial test and evaluation of such API Calls."* Production use needs
> your own SAP licence. SAP HANA express edition, used for the tests here, is
> itself licensed for development and testing only. See
> [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).

In a contract:

```yaml
source:
  kind: hana
  location: SAPABAP1.BKPF
  options:
    host: hana.example.com:30015
    user: ARTIO_READER
  credential: vault:secret/data/hana#password
```

Or a query, for the delta reads that are most of what anyone wants from HANA:

```yaml
source:
  kind: hana
  options:
    host: hana.example.com:30015
    user: ARTIO_READER
    query: SELECT BUKRS, BELNR, WRBTR, BUDAT FROM SAPABAP1.BKPF WHERE CPUDT >= '20260901'
  credential: vault:secret/data/hana#password
```

## Options

| | |
|---|---|
| `host` | `host:port` of the index server. Required. |
| `user` | Database user. Required. |
| `query` | A SELECT to run instead of reading a table whole. |
| `schema` | The session's default schema, for an unqualified table or query. |
| `tls_skip_verify` | `"true"` for TLS without checking the server's certificate (a self-signed test server). Unset or `"false"`, the certificate is verified. TLS is never off. |
| `tls_root_ca` | A PEM file of the CA that signed the server's certificate, when it is not in the system trust store. |
| `tls_server_name` | When the certificate names something other than the host dialled. |
| `fetch_size` | Rows per round trip, a positive number. go-hdb's default otherwise. |

Any other option is refused, so a misspelling is an error rather than a
setting silently not applied. (`tls: off`, from before 0.1.0, is refused with a
message naming `tls_skip_verify`.)

The password arrives as a credential the platform resolves, and is handed to
go-hdb's connector directly — never put in a connection string. This connector
never logs it and keeps it out of every error. database/sql holds it inside the
connector for as long as the source is open; `Close` releases it.

## Discovery

The connector offers artio-connect's `Tables` and `Keys`: the tables and views
a person could onboard (of one schema, or of every schema but HANA's own), and
each table's primary key in key order with its NOT NULL columns. The account
needs `CATALOG READ`, or the objects' own privileges, for these.

## How values arrive

Every value is text — the contract's rule, and the right one: typing belongs
to a schema a person agreed to, not to whatever a sample of rows suggested.

| HANA | as text |
|---|---|
| `NULL` | absent (`present[i]` false), which becomes a NULL downstream |
| `''` | present, empty — a *different* thing from NULL, and kept different |
| `DECIMAL(p,s)` | the digits, at the scale the column declares: `1234.50`, not `1234.5`; never an exponent |
| `TINYINT` … `BIGINT` | `-42` |
| `REAL`, `DOUBLE` | shortest round-trip at the column's precision, never an exponent: `0.1`, `1000000000000000000000`; `NaN`, `Infinity`, `-Infinity` |
| `BOOLEAN` | `true`, `false` |
| `DATE`, `DAYDATE` | `2026-09-11` |
| `TIME`, `SECONDTIME` | `14:30:05` |
| `TIMESTAMP`, `SECONDDATE`, `LONGDATE` | `2026-09-11T14:30:05.1234567` — no `Z`: HANA's timestamps have no zone |
| `BLOB`, `VARBINARY`, `ST_GEOMETRY` | lowercase hex: `deadbeef` |
| `NCLOB`, `NVARCHAR`, `VARCHAR` | as they are |

These are artio-connect's text forms; a value of a type with no form is an
error naming the column, never a guess.

## A table name is quoted; a query is not

`location` becomes `SELECT * FROM …`, and no SQL dialect has a placeholder for
an identifier — so it is either quoted or it is an injection, and it is the
field somebody fills in from a form. It is `TABLE` or `SCHEMA.TABLE`, split at
the first dot, and each part is sent as a quoted identifier, exactly as
written. That is what lets mixed-case names and SAP namespace tables
(`SAPABW./BIC/AZSALES00`) be read, and it means **case matters**: write names
as the catalog spells them, which is how `Tables` lists them. A name with a dot
or a quote in it is written in double quotes, SQL style: `"my.schema"."T"`.

`options.query` is taken as written. Whoever authored the contract is trusted
with SQL; refusing would make the connector useless for the reads that matter.

## Status

**v0.1.0. Contract-conformant, and run against SAP HANA express 2.0 — not
yet against a production S/4HANA system.**

The conformance suite and every unit test run against a scripted
`database/sql` driver, which covers everything between `database/sql` and the
contract. `live_test.go` runs the conformance suite (discovery included), a
type-by-type check of the text forms, a mixed-case namespaced table, and an
authentication failure against a real instance; it is skipped unless
`ARTIO_HANA_HOST`, `ARTIO_HANA_USER` and `ARTIO_HANA_PASSWORD` are set. Those
tests passed against HANA express 2.0 on an amd64 host on 2026-12-06, and the
Artio platform demo read 36,000 rows from it through this connector, end to
end, and compared every value with what was loaded.

What that does not cover is a production SAP system: its namespaced tables,
NCLOBs and sizes, and the privileges a real reader account is given. Run the
live tests against yours before trusting this with it.

```
go test ./...                       # contract conformance, no server needed
ARTIO_HANA_HOST=... ARTIO_HANA_USER=... ARTIO_HANA_PASSWORD=... \
  go test -run TestLive ./...       # against a real HANA
```

`testdata/hana-express/` starts one on Docker (amd64 only).

## What CI runs

- Every push and pull request (`.github/workflows/ci.yml`): `ci/check.sh` —
  gofmt, vet, build, `go test -race` against the scripted driver,
  `go mod verify` and govulncheck. No HANA.
- Nightly, on demand, and on a push to `main` that changes the connector,
  `go.mod`/`go.sum` or the HANA express setup (`.github/workflows/live.yml`):
  `testdata/hana-express/up.sh` starts SAP HANA express edition 2.0 on the
  runner, and `go test -run TestLive` runs against it. Every `TestLive*` must
  pass; a skip fails the job. The image is several gigabytes and needs about
  8 GB of memory, which is why it is not on every push. HANA express is
  licensed for development and testing; this is a test run.

Not run in CI: a production S/4HANA system, HANA Cloud, and Windows.

## Why this exists twice over

It reads HANA, and it is the test of whether the connector contract is a
contract. A contract only ever implemented by its own authors, for a
tab-separated file, has not been tested. SAP HANA is proprietary, typed,
credentialed, enormous and awkward — which makes it the useful thing to try.

It fitted the contract's three methods without changing them, and what
building it found out — gaps, and the obligations that became part of
artio-connect v1 — is written down in [FINDINGS.md](FINDINGS.md), the more
useful half of this repository if you are working on the contract rather than
on HANA.

## Licence

Apache-2.0; see [LICENSE](LICENSE), [NOTICE](NOTICE) and
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md). Versioning:
[STABILITY.md](STABILITY.md), [CHANGELOG.md](CHANGELOG.md). Security reports:
[SECURITY.md](SECURITY.md). The driver is [SAP's own go-hdb][go-hdb] — pure Go, Apache-2.0,
speaking the HANA SQL Command Network Protocol directly, so there is no cgo
and no proprietary SAP client anywhere in the build. The Apache-2.0 licence
covers go-hdb's code, not the use of SAP products through it; see SAP's terms
near the top of this file.

[go-hdb]: https://github.com/SAP/go-hdb
