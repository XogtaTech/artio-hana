# Changelog

`STABILITY.md` says what a 0.x release may change. Each entry names what a
contract or a deployment has to change, if anything.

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
