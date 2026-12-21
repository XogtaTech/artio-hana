# Contributing to artio-hana

## Sign-off

Every contribution needs a Developer Certificate of Origin 1.1 sign-off. Read
<https://developercertificate.org/>, then commit with `git commit -s` so the
`Signed-off-by:` trailer is there. Nobody may add one on somebody else's
behalf — it is a personal attestation that you had the right to contribute the
work, and a maintainer or an assistant writing it for you makes it worthless.

## Before you open a pull request

```
sh ci/check.sh       # gofmt, vet, race tests, mod verify, govulncheck; no HANA needed
```

`ci/check.sh` needs network access to the Go module proxy (the modules
`go.mod` pins); for an air-gapped run, fill the module cache first and run
it with `GOPROXY=off`. govulncheck is fetched and run too; set
`GOVULNCHECK=skip` without network.

And if you can reach one:

```
ARTIO_HANA_HOST=... ARTIO_HANA_USER=... ARTIO_HANA_PASSWORD=... \
  go test -run TestLive ./...
```

## What a good change looks like here

This connector reads a production ERP with credentials that can see
everything in it. Three kinds of change need more than a passing test:

- **Anything that builds SQL.** `location` becomes part of a SELECT and
  there is no placeholder for an identifier in any dialect, so quoting is the
  only thing between a form field and an injection. A change there needs a
  test asserting the exact statement, against `statement()` directly. Do not
  assert through `Open`: an earlier test did, saw the stub driver reject an
  unknown query, and called it a refusal — it passed with the protection
  deleted.
- **Anything on the credential path.** The password goes to go-hdb's
  connector and nowhere else; `scrub` is the backstop for what a driver
  echoes, and has a test with a stub that echoes it in every escaped form.
- **Anything that formats a value.** A wrong value is worse than an error,
  because nothing downstream can tell. Decimals especially: the scale comes
  from the column, not from the value, and `big.Rat` normalises the evidence
  away.

Otherwise: one thing per pull request, a test that fails without the change,
and a commit message that says why rather than what.

## The contract

This connector implements `github.com/xogtatech/artio-connect` and does not
reach into the platform for anything else. If a change here needs something
from inside Artio Ingest, that is a finding about the contract — write it up in
FINDINGS.md and raise it there, rather than working around it.

## Reporting a vulnerability

Privately, to `security@xogtatech.com`. See SECURITY.md.

## Licence

Contributions are accepted under the Apache License 2.0.
