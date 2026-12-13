# artio-hana stability policy

artio-hana is **v0.x**. It conforms to the artio-connect v1 contract and has
been run against SAP HANA express 2.0 (see `README.md`, Status), but not yet
against a production S/4HANA system, and it will not promise v1 stability
until it has.

## What 0.x means here

- **Minor releases (0.1 → 0.2) may change behaviour a contract relies on:**
  an option renamed or removed, a value's text form for a HANA type not yet
  covered, a default. Each is in `CHANGELOG.md` with what to change.
- **Patch releases (0.1.0 → 0.1.1) do not.** Bug fixes only; a value that was
  rendered wrongly and is now rendered in the contract's documented form
  counts as a fix, and is called out.
- **What this connector does not control does not change in any release:**
  the text forms are artio-connect's (fixed for its v1), and `NULL` is absent
  while `''` is present.

## The contract

artio-hana requires `github.com/xogtatech/artio-connect` v1.1.0 or later. It
registers as `hana` through `connectv2` with `Tables` and `Keys`, which also
registers it with package `connect` for v1 platforms, and passes
`connectv2.Verify` and `connect.Verify` against both the scripted driver and
a live server. It will follow artio-connect's v1 policy: a later
artio-connect v1 minor does not require a change here. `connectv2` is
experimental in artio-connect until a release note says otherwise, and this
connector's v2 behaviour (capabilities, what is pushed down) may change with
it in a minor release here.

## Supported Go versions

The floor is go-hdb's: Go 1.26.0 for go-hdb v1.18.4. It moves when go-hdb's
does, in a minor release with a note.

## Path to v1

A v1.0.0 needs a run against a production SAP system — an S/4HANA schema with
its namespaced tables, its NCLOBs and its sizes — and a decision on the open
items in `FINDINGS.md` that would change behaviour (declared types, a restart
point).
