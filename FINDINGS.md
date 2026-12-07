# What building this found out about the contract

artio-hana exists to answer a question: can a real, awkward, commercially
important source be written against the published connector contract without
changing it? A contract that has only ever been implemented by its own authors,
for a tab-separated file, has not been tested.

**Short answer: yes, for reading — and it changed the contract around the
reading.** The three methods of `Source` expressed SAP HANA as they were. That
is the result worth leading with, because the failure mode being checked for
was "the interface only fits the sources it was extracted from".

It was not "without a single change to artio-connect", which an earlier
version of this file said. Building and then releasing this connector
changed the contract in ways recorded below and in artio-connect's
CHANGELOG for v1.0.0: discovery (`Tables`, `Keys`) was added because of gap 4;
the credential sentinel joined the suite because of gap 5; and a release
review found that the contract had never said what the context given to
`Open` bounds, whether an error is final, what `Next` returns after `Close`,
or which text form a timestamp takes — and that this connector had answered
each of those differently from what v1 now requires.

Below is what fitted, what did not, and what the port changed about this
connector rather than about the contract.

## What the contract got right

**`present[]` generalises further than it was designed to.** It was invented
for JSONL, where an object can omit a key. A relational source has no concept
of a missing column — every row has every column — so the expectation was that
HANA would set `present[i]` true throughout, as CSV does, and the slice would
be dead weight.

It is the opposite. SQL NULL and `''` are different values, and the contract
already says an absent field becomes a NULL downstream while an empty one
becomes an empty string. That is *exactly* the distinction HANA is drawing.
Mapping NULL to absent was the obvious implementation and it was right first
time. Collapsing them, which is what a two-valued contract would have forced,
turns every NULL NVARCHAR in an SAP system into an empty string with nothing
downstream able to tell which it was.

**`Options` as a free map earned itself.** This connector needs host, user,
query, schema, tls, tls_server_name and fetch_size. Under a struct of named
fields, every one of those would have been a change to the SDK — which is to
say, a new version of the platform before anybody could read a HANA table with
a non-default certificate name.

**`Credential` as a func is the right shape.** It is called once, and a
connector that does not need one never causes a vault round trip. "Nothing
retains it" was not true of the first version: database/sql keeps the
password inside the driver's connector until the pool is closed, which for a
source is `Close`. The README now says so rather than claiming otherwise.

**The conformance suite is not ceremony.** Sticky EOF, Close-twice,
Close-after-EOF and cancellation were all constraints this connector had to be
written to satisfy rather than things it satisfied by accident. Sticky EOF in
particular: without it a platform retry after a mid-stream network error would
silently re-read from the start and double a load.

It was also not strict enough. This connector returned `io.EOF` after a
mid-stream error — a failed read that, asked once more, looked complete — and
its own test asserted that it should. v1 makes errors final and the suite
checks it, by cancelling a read and asking three times.

## What the contract cannot express

These are real gaps. None of them blocked this connector; all of them cost it
something.

### 1. Column types are discarded at the boundary

`Columns() []string`. HANA knows every column's type, precision and scale
authoritatively — it is a typed database with a catalog, not a text file — and
the contract throws all of it away so the platform can re-infer downstream what
the source already knew.

This is not theoretical. It produced the one real defect found while writing
this connector. go-hdb returns DECIMAL as an exact rational (its own
`Decimal`, `type Decimal big.Rat`, or with Go 1.26 a value with database/sql's
`Decompose`), and either way it normalises:
`DECIMAL(10,2)` holding `1234.50` arrives as `12345/10`, and a reader that
renders from the value alone writes `"1234.5"`. Every row then disagrees with
the next about how many places the column has — from a type that exists to fix
exactly that. The fix was to read the declared scale from
`ColumnTypes().DecimalSize()`, which the connector uses internally and then
cannot pass on.

For a file source, inference is unavoidable and the contract's position is
correct. For a relational source it is a regression: the platform will infer,
from sampled text, a type the source could have stated.

**Suggested for contract v2:** an optional `Typed` interface a connector may
also satisfy, reporting a declared type per column. Optional, so no existing
connector breaks, and so the platform's inference remains the default.

### 2. Nothing can be pushed down

No predicate, no projection, no row limit. `SELECT *` against an SAP table is
not a viable default — BSEG is routinely billions of rows — so this connector
takes `options.query` and lets the contract author write SQL.

That works and is the right escape hatch, but it has a cost the platform pays:
a query is an opaque string. The platform cannot know which columns were
selected, cannot construct an incremental read generically, and lineage records
"a query" rather than a table and a predicate.

**Suggested for contract v2:** an optional interface for projection and a
bounded row count, which most sources can honour and the rest can ignore.

### 3. There is no restart point

A run that fails at row forty million restarts at zero. The contract has no
notion of a cursor a connector could resume from, and for a source where a full
read is measured in hours that is the difference between a retry and a
re-extraction.

This is the gap that will hurt first in production.

### 4. No metadata discovery — closed in v1

A connector could not answer "what tables exist here". The authoring UI could
offer a file picker because the platform knows about files; it could not offer
a table picker for HANA, so somebody typed `SAPABAP1.BSEG` into a box and found
out whether it was right when the run failed.

**Closed.** `Registration.Tables` and `Registration.Keys` are optional
discovery functions, taking request structs so they can grow within v1. This
connector implements both from `SYS.TABLES`, `SYS.VIEWS`, `SYS.CONSTRAINTS`
and `SYS.TABLE_COLUMNS`, with the schema filter and the exclusion of HANA's
own schemas in the SQL.

It immediately found a mismatch: `Tables` listed names that `Open` refused,
because a table name was checked against a pattern of plain identifier
characters and SAP's namespaced tables (`/BIC/AZSALES00`) and any mixed-case
name failed it. Names are now quoted rather than pattern-checked, so whatever
`Tables` lists, `Open` reads.

### 5. The contract states obligations about credentials but not about errors

`Config` documents that a connector must not log a credential, must not put it
in an error, and must not retain it. Good — but nothing in the contract or the
suite checks it, and the obligation is easy to breach without meaning to: a
DSN carries the password, and a driver that echoes what it was given turns a
typo in a hostname into a disclosure in whatever log catches it.

This connector scrubs, and has a test that fails if it stops. That should be a
conformance check rather than something each connector author remembers.

**Done in v1:** `Verify` opens every fixture with a sentinel credential and
fails if it appears in any error from `Open`, `Next` or `Close` — as written,
or in any form URL escaping gives it.

That last clause is from this connector. A release review found that a
password with a space in it (`my pass+1`) reached an error as `my%20pass+1`:
the DSN escaped it as URL userinfo, and the scrubber searched for the password
as written and as a query string escapes it, which is a different form. The
fix was not a better scrubber but no DSN: the password now goes straight to
go-hdb's `NewBasicAuthConnector`, and there is no string to leak. The
scrubber stays as a backstop and knows every form.

## The bug a stub cannot find

Everything above was learned by writing the connector. This was learned by
distrusting the test harness, and it is the most useful thing in this file.

The scripted driver returned `*big.Rat` for a DECIMAL, because that is what
go-hdb's documentation calls a Decimal: *"the driver representation of a
database decimal field value as big.Rat"*. Every test passed.

go-hdb does not return `*big.Rat`. It returns

```go
type Decimal big.Rat
```

A **named type** defined on `big.Rat`, which in Go inherits none of
`big.Rat`'s methods. It matched no case in the renderer's type switch, fell
through to `fmt.Sprint`, and produced:

```
{{false [2469]} {false [2]}}
```

That is `1234.50`. Every amount in an SAP system would have arrived in the
warehouse as Go struct internals — not as an error, not as a crash, but as a
string that looks like data, in a column typed as text, with fifteen tests
green and a conformance suite that passed.

It was found by constructing go-hdb's own type and putting it through the
renderer — four lines, no server. The stub had been modelled on the
documentation, so it tested the documentation.

Two things changed as a result.

**`driver.Valuer` is consulted first.** It is the standard library's own
escape hatch for a driver's private types, and go-hdb's `Decimal`,
`NullDecimal`, `NullLob` and `NullBytes` all implement it. One rule covers
four types, and future ones, and other drivers'.

**There is no `fmt.Sprint` fallback any more.** An unrecognised type is now an
error naming the column and the Go type. Rendering something nobody
anticipated is how this got that far: a wrong value is worse than an error
precisely because nothing downstream can tell, and a fallback that always
produces *something* guarantees the failure is silent.

**And the stub now returns go-hdb's real types**, so the conformance fixture
exercises the path that was broken. A test harness modelled on what a
dependency is documented to do tests the documentation; the harness has to be
modelled on what the dependency does.

## What this connector had to get right that the contract does not mention

- **A table name is not a bind parameter.** No SQL dialect has a placeholder
  for an identifier, so `Location` in a SELECT is either quoted or it is an
  injection — and `Location` is a field somebody fills in from a form. Each
  part is sent as a quoted identifier; an earlier pattern of allowed
  characters was safe but refused real SAP names.
- **Passwords contain `@`, `/` and spaces.** Routinely, in SAP estates. A DSN
  built by concatenation points at a different host when one arrives, and one
  built properly escapes the password into a form an error-scrubber has to
  know about. Not building one at all is the fix.
- **Sessions are what a HANA administrator counts.** The pool is pinned to one
  connection: a source is read by one goroutine in order, and a pool that opens
  five costs five sessions per pipeline for nothing.
- **BLOBs are hex.** A binary column pasted raw into a text pipeline is not
  recoverable and may not be valid UTF-8. (Lowercase since v1, which fixed
  one form for every connector.)
- **A timestamp is not UTC because a driver says so.** go-hdb hands a HANA
  TIMESTAMP over as a `time.Time` in UTC, and the first version wrote it with a
  `Z`. HANA's timestamps have no zone; v1's text forms say a zone-less value
  carries no designator, and this connector now writes none.
- **NULL can arrive wrapped.** go-hdb's `NullDecimal` and friends hold a NULL
  inside a struct; unwrapped, it became a present empty string rather than an
  absent field — and the test written for it asserted the wrong answer.

## What is proven, and what is not

The conformance suite and every unit test run against a scripted
`database/sql` driver, which covers everything between `database/sql` and the
contract — NULL handling, value formatting, EOF, errors, Close, cancellation —
and none of the wire protocol.

For a long time that was all. SAP HANA Express is amd64 only and its
persistence layer requires Linux kernel AIO; under Docker Desktop's x86-64
emulation on Apple Silicon `io_setup(2)` returns `ENOSYS` and the nameserver
dies during persistence initialisation, whatever the configuration.
`testdata/hana-express/up.sh` detects this in two seconds and says so.

On an amd64 host it runs. `live_test.go` — the conformance suite with
discovery, every type's text form, a mixed-case namespaced table, and a failed
login — passed against HANA express 2.0 on 2026-12-06, and the Artio platform
demo read 36,000 rows through this connector and compared each value with the
row it loaded.

What is still not proven is a production SAP system: S/4HANA's own schemas,
NCLOB-heavy tables, billions of rows in BSEG, and the privileges a real
reader account holds. That is why this is v0.1.0.

The decimal bug above is the argument for running the live tests on every
change. It was caught without a server, but only because the driver's type
was constructed by hand on suspicion. The next one of its kind will not be
found that way.
