# Changelog

`STABILITY.md` says what a 0.x release may change. Each entry names what a
contract or a deployment has to change, if anything.

## Unreleased

- CONTRIBUTING.md says what `ci/check.sh` needs from the network, and how to run
  it air-gapped.

## v0.3.0 — 2026-12-21

Requires `github.com/xogtatech/artio-connect` v1.5.0, which adds read
consistency and the reported transport to contract v2. Contracts and
deployments change nothing.

- **Every plan reports its transport through the contract.** The plan's
  `Transport` (artio-connect v1.5.0) is `tls-verified` or `tls-unverified`,
  with `options.tls_skip_verify` named when it chose the latter and a note
  naming the host, so a platform records it with the read's evidence rather
  than finding it only in the session's warning. `hana.Transport(cfg)` gives
  the same without connecting, and its constants are now artio-connect's
  (`connectv2.TransportTLSVerified`, `connectv2.TransportTLSUnverified`),
  with the same values. Tests: the plan's transport, settings and note for
  each value of `tls_skip_verify`, and agreement with `Transport`.

- **`tls_skip_verify: "true"` is warned and reported.** It stays allowed
  (the HANA system is the customer's), and is no longer silent: every
  session writes `hana: WARNING: TLS to HOST without verifying the server's
  certificate (options.tls_skip_verify); transport=tls-unverified` to
  standard error, which the platform forwards into the run's log, and
  `hana.Transport(cfg)` reports the transport (`tls-verified` or
  `tls-unverified`) and the setting for a platform that compiles the
  connector in to record with the read. A value other than true or false
  is still refused. Tests: the warning on each session, none for verified
  TLS, and `Transport` for each value.

- **The connector declares its read consistency: `best_effort`.** Every plan
  says so, and a read that requires a snapshot is refused before it starts
  (by the platform, and by the connector's own plan when asked directly).
  The README's "Read consistency" says what a keyed table, a keyless or
  partitioned one, a view and a query read each represent.
- Tests: the conformance suite's consistency case, with a row updated and a
  row inserted while every key-range split is part-read.

## v0.2.1 — 2026-12-14

Fix only; contracts and deployments change nothing.

- **BLOB, CLOB, NCLOB and TEXT values came back empty when the connector was
  built with Go 1.27**, with no error. From Go 1.27 `database/sql` reads a
  LOB itself and hands the connector its bytes, and go-hdb's `ScanLobBytes`
  then writes nothing (from Go 1.28 it panics). A value that is already
  bytes or a string is now used as it is; only a LOB locator goes through
  `ScanLobBytes`, as on Go 1.26. A build with Go 1.26 was not affected.
- CI also runs vet and the tests on Windows with Go 1.26 and with the newest
  Go.

## v0.2.0

Contract v2. Requires `github.com/xogtatech/artio-connect` v1.1.1 (v1.1.0
added `connectv2`, where it is experimental; v1.1.1 fixes `ToV1` handing out
buffered rows after cancellation, which is how a v1 platform reads this
connector) and Go 1.26.

### Behaviour changes — check your contracts

These apply to every reader, including a v1 platform that knows nothing of
contract v2, because `hana.Open` is now the v2 connector behind
`connectv2.ToV1`.

- **A table is read through the catalog**, not `SELECT *`: its columns and
  types come from `SYS.TABLE_COLUMNS` (`SYS.VIEW_COLUMNS` for a view), its
  key from `SYS.CONSTRAINTS`, its partitions from `SYS.M_CS_TABLES`. The
  reading user needs read access to them, as `Tables` and `Keys` already
  did.
- **A table with a primary key comes back in key order**, and a large one is
  read in several sessions, one after another (one per partition of a
  partitioned table; otherwise ranges of the first key column, `split_rows`
  rows each, default 1,000,000). `resume: "false"`
  reads it unordered again, still split by `split_rows`.
- **A column of an unmapped type fails at open**, naming the HANA type,
  rather than at its first non-NULL value.
- **A query with two columns of the same name is refused**; give one an
  alias.

### Added — contract v2

- **Registers through artio-connect's `connectv2`.** A v1 platform reads the
  same code through `connectv2.ToV1`; `hana.Open` is that adapter.
- **Typed values.** Types and nullability from the catalog for a table, from
  the driver for a query. `DECIMAL(p<=18,s)` is read as an unscaled `int64`
  straight from the driver's coefficient, without `math/big`; larger and
  floating decimals as canonical text.
- **Projection and filter pushdown** on table reads, as bound parameters in
  exact `CAST`s; string orderings are never reported applied (README, "What
  is pushed down").
- **Splits** by table partition, else by ranges of the first primary-key
  column; **resume tokens** on the primary key; an optional **watermark**.
- New options `split_rows`, `watermark`, `resume`.

## v0.1.0

The first public release. Module path `github.com/xogtatech/artio-hana`;
requires `github.com/xogtatech/artio-connect` v1.0.0 and Go 1.26.

Run against SAP HANA express 2.0: the live tests passed, and the Artio
platform demo read 36,000 rows from it end to end and compared every value.
Not yet run against a production S/4HANA system.

Compared with the pre-release that lived inside Artio Ingest:

### Options — change your contracts

- **`tls: off` is now `tls_skip_verify: "true"`.** It always meant "TLS
  without checking the certificate", never "no TLS". `tls` is refused with a
  message naming the new option. Unset still means TLS with the certificate
  verified; TLS is never off.
- **`tls_root_ca`** is new: a PEM file of the CA that signed the server's
  certificate.
- **Unknown options are refused** rather than ignored, so a misspelling is an
  error at open instead of a setting silently not applied.
- **`fetch_size` must be a positive number.** Anything else was ignored and
  is now an error.

### Values — the contract's text forms

- **TIMESTAMP, SECONDDATE and LONGDATE have no zone designator.** They were
  written with a trailing `Z`, claiming UTC for a type that has no zone:
  `2026-09-11T14:30:05.1234567`, not `…Z`.
- **TIME keeps a non-zero fraction**: `HH:MM:SS[.fffffffff]`.
- **Binary is lowercase hex** (`deadbeef`), not uppercase.
- **Floats are never written with an exponent** (`1e21` is
  `1000000000000000000000`); a REAL is written at its own precision (`0.1`,
  not `0.10000000149011612`); NaN and infinities are `NaN`, `Infinity`,
  `-Infinity`.
- **A NULL inside a driver wrapper** (go-hdb's `NullDecimal`, `NullBytes`,
  `NullLob`) is absent, as a bare NULL is. It was a present empty string.

### Table names

- **Names are quoted, not pattern-checked.** `location` is `TABLE` or
  `SCHEMA.TABLE`, each part used exactly as the catalog spells it and sent as
  a quoted identifier, so mixed-case names and SAP namespace tables
  (`SAPABW./BIC/AZSALES00`) can be read. A name containing a dot or a quote is
  written in double quotes. **Case now matters**: `sapabap1.bkpf` no longer
  reaches `SAPABAP1.BKPF`.
- **`Keys` accepts any schema name** (it is a bind parameter); only an empty
  one is refused.

### Discovery

- `Tables` and `Keys` implement artio-connect v1's request structs.
  `TablesRequest.Schema` and HANA's own-schema exclusions are applied in the
  SQL; `KeysRequest.Tables` narrows the key queries to the named tables.
  `options.schema` no longer filters a listing; it is the session's default
  schema only.

### Credentials and errors

- **The password is never put in a string.** The connector uses go-hdb's
  `NewBasicAuthConnector` instead of building a DSN; a password with a space
  in it previously reached an error URL-escaped, where the scrubber did not
  look for it. The scrubber stays as a backstop and now covers every escaped
  form, and errors from `Next` and `Close` as well as from `Open`.
- **Errors are final.** After a failure `Next` keeps returning an error; it
  returned `io.EOF`, which made a failed read look complete.
- **Cancelling the context stops a read**: `Next` checks it on every row.
- **`Next` after `Close` is an error.**
