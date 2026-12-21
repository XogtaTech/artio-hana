# artio-hana

Reads SAP HANA tables and queries through the published connector contract.

```sh
go get github.com/xogtatech/artio-hana@v0.2.1
```

```go
import _ "github.com/xogtatech/artio-hana"   // registers itself as "hana"
```

A connector for [artio-connect](https://github.com/xogtatech/artio-connect): a
platform built with it reads HANA as it reads any other connector's source.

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

## SAP's terms

> This connector talks to HANA through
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

## Options

| | |
|---|---|
| `host` | `host:port` of the index server. Required. |
| `user` | Database user. Required. |
| `query` | A SELECT to run instead of reading a table whole. |
| `schema` | The session's default schema, for an unqualified table or query. |
| `tls_skip_verify` | `"true"` for TLS without checking the server's certificate (a self-signed test server). Allowed — the HANA system is the customer's — and warned on every session: `hana: WARNING: TLS to HOST:PORT without verifying the server's certificate (options.tls_skip_verify); transport=tls-unverified`, on standard error, which the platform forwards into the run's log. Every plan reports the transport (`tls-verified` or `tls-unverified`), the setting and a note through the contract (`connectv2.Plan.Transport`), which the platform records with the read; `hana.Transport(cfg)` gives the same without connecting. Unset or `"false"`, the certificate is verified. TLS is never off. |
| `tls_root_ca` | A PEM file of the CA that signed the server's certificate, when it is not in the system trust store. |
| `tls_server_name` | When the certificate names something other than the host dialled. |
| `fetch_size` | Rows per round trip, a positive number. go-hdb's default otherwise. |
| `split_rows` | Rows per primary-key range split of an unpartitioned table (contract v2); 1000000 by default. |
| `watermark` | A NOT NULL column to offer as the plan's watermark, for incremental reads (contract v2). |
| `resume` | `"false"` to read a table unordered, with no resume tokens. By default a table with a primary key is read in key order, so a failed read can carry on. |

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

## Contract v2: types, pushdown, splits, resume

The connector registers through artio-connect's `connectv2`
(experimental there): a v2 platform reads typed columnar batches and can push
work down; a v1 platform reads the very same code through
`connectv2.ToV1` as text rows in the forms below. There is one
implementation, so the two cannot disagree.

| capability | what it covers |
|---|---|
| projection | A table read selects only the columns asked for (plus the key, when a resume token needs it). A query read runs the query as written and drops the other columns in the connector. |
| filter | On a table read, each conjunct HANA evaluates exactly as `connectv2.Eval` does is sent as a `WHERE` with bound parameters and reported applied; the rest is reported not applied and evaluated by the platform. Nothing is pushed into a query read. |
| partitions | A partitioned table: one split per partition (from `M_CS_TABLES`), grouped when `max_splits` is smaller, read with `FROM t PARTITION (n, ...)`. Any other table with a primary key: ranges of its first key column, one split per `split_rows` rows, the boundaries from an `NTILE` over the key. A query, a view, or a table without a usable key: one split. |
| resume | On a table with a primary key, rows come in key order and every batch carries the last key read; a split reopened at a token reads the keys after it (`k1 > ? OR (k1 = ? AND k2 > ?) ...`). |
| watermark | `options.watermark`, which must be a NOT NULL column. |
| consistency | `best_effort`, declared: no snapshot reads (see below). |

### Read consistency

Every plan says `best_effort`, and a read that requires a snapshot is refused
before it starts. Each split is one `SELECT`, which HANA answers from one
statement-level snapshot, so the rows of one split are one state of the
table. What a whole read represents depends on its shape:

| read | splits and resumes | what the rows represent |
|---|---|---|
| table with a primary key | key ranges or partitions, each its own statement; a resume is a new statement after the last key | each split the table at the moment its statement (or its resume) started; splits and resumes can differ |
| partitioned table without a key | one split per partition group, no resume tokens | each split its own moment; a failed split is read again from its start |
| view, query, unpartitioned table without a key | one split, one statement, no resume tokens | a read that finishes is one state; a retry is a new statement at a new moment, and there is no snapshot to name or read again |

HANA holds statement and transaction snapshots on one connection; splits read
on separate connections, and by separate processes, cannot share one.

### What is pushed down

Every literal is a bind parameter wrapped in a `CAST` to a type that holds it
exactly — HANA otherwise types a parameter from the column it is compared
with, and `1.005` compared with a `DECIMAL(10,2)` would be rounded to `1.01`
first. Every identifier is quoted. No value is ever written into SQL text.

| column type | pushed down |
|---|---|
| `TINYINT` … `BIGINT`, `DECIMAL`, `SMALLDECIMAL`, `DOUBLE`, `DATE` | every comparison, `IN`, `IS [NOT] NULL` |
| `TIME`, `SECONDDATE` | every comparison, when the literal is whole seconds |
| `TIMESTAMP`, `LONGDATE` | every comparison, when the literal is a multiple of 100 ns |
| `NVARCHAR`, `VARCHAR`, `VARBINARY`, `BOOLEAN` | `=`, `<>`, `IN` and the null tests only |
| `REAL`, `CHAR`, `NCHAR`, `ALPHANUM`, `SHORTTEXT`, LOBs, spatial | the null tests only |

`AND` and `OR` are pushed down when every part of them is. String equality
in HANA is binary — case, accents, trailing spaces and normalisation forms all
distinct, which `TestLiveStringEqualityIsBinary` asserts against the server —
but HANA orders strings by their CESU-8 bytes (UTF-16 order), which is not the
code-point order the contract defines for characters above U+FFFF, so string
`<`, `<=`, `>`, `>=` are never reported applied. A NaN or infinite float
literal, or a decimal literal of more than 38 digits, is not pushed down.

### Types

| HANA | contract v2 | v1 text |
|---|---|---|
| `NULL` | null | absent (`present[i]` false), which becomes a NULL downstream |
| `''` | `""` | present, empty — a *different* thing from NULL, and kept different |
| `DECIMAL(p,s)`, p ≤ 18 | `decimal(p,s)`, the unscaled `int64` read straight from the driver's coefficient — no `math/big` | the digits at the declared scale: `1234.50`, not `1234.5`; never an exponent |
| `DECIMAL(p,s)`, p > 18 | `decimal(p,s)`, canonical text | as v2 |
| `DECIMAL` (floating), `SMALLDECIMAL` | `decimal`, canonical text with the fewest digits | as v2 |
| `TINYINT` … `BIGINT` | `int64` | `-42` |
| `REAL`, `DOUBLE` | `float64`; a REAL as the decimal the column shows (`0.1`, not `0.10000000149011612`) | shortest round-trip, never an exponent; `NaN`, `Infinity`, `-Infinity` |
| `BOOLEAN` | `bool` | `true`, `false` |
| `DATE`, `DAYDATE` | `date` | `2026-09-11` |
| `TIME`, `SECONDTIME` | `time` | `14:30:05` |
| `TIMESTAMP`, `SECONDDATE`, `LONGDATE` | `timestamp` (no zone) | `2026-09-11T14:30:05.1234567` — no `Z`: HANA's timestamps have no zone |
| `BLOB`, `VARBINARY`, `ST_GEOMETRY` | `bytes` | lowercase hex: `deadbeef` |
| `NCLOB`, `NVARCHAR`, `VARCHAR` | `string` | as they are |

A table's types and nullability come from the catalog (`SYS.TABLE_COLUMNS`,
`SYS.VIEW_COLUMNS`); a query's from the driver's description of its result.
A column of a type with no mapping is an error naming it, never a guess.

### Limits

- A query read (`options.query`) is one split, gives no resume tokens and has
  nothing pushed into it: the SQL is run exactly as written. So does a view,
  and a table with no primary key gives no tokens either; such reads restart
  from the beginning.
- Ordering a read by its key, which resume needs, costs HANA a sort; `resume:
  "false"` reads unordered.
- Key-range splits cost a `COUNT(*)` and, above `split_rows`, an `NTILE` over
  the key when the read is planned.
- Partition splits need read access to `M_CS_TABLES`; without it a
  partitioned table is split by key ranges instead.
- `connectv2` and process protocol 2 are experimental in artio-connect.

## A table name is quoted; a query is not

`location` becomes the `FROM` of every statement the connector writes, and no SQL dialect has a placeholder for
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

**v0.2.1. Contract-conformant, and run against SAP HANA express 2.0 — not
yet against a production S/4HANA system.**

The v1 and v2 conformance suites and every unit test run against a scripted
`database/sql` driver, which covers everything between `database/sql` and the
contract; for v2 it reads back the SQL the connector writes, parameters and
all, and evaluates it (`fake_test.go`). Whether HANA evaluates that SQL the
same way is what the live tests are for: `TestLiveV2Conformance` runs
`connectv2.Verify` over the wire against partitioned, key-ranged and
composite-key tables, and `TestLiveThroughput` logs v1 against v2 read rates. `live_test.go` runs the conformance suite (discovery included), a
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
- Nightly, on demand, and on a push to `main` or a pull request that changes
  the connector, `go.mod`/`go.sum` or the HANA express setup
  (`.github/workflows/live.yml`):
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
