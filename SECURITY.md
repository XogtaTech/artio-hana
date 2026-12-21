# Security Policy

## Supported versions

| Version | Status |
|---|---|
| `main` | Security fixes land here first |
| Latest 0.x minor | Supported until the next minor |
| Anything older | Unsupported |

artio-hana is 0.x (`STABILITY.md`): it has been run against SAP HANA express
2.0, not yet against a production S/4HANA system. Read the Status section of
the README before deploying it.

## Reporting a vulnerability

**Email: security@xogtatech.com** (PGP available on request).

Please do not open a public issue for anything exploitable. We aim to
acknowledge within 3 business days and to publish a fix within 90 days, sooner
for something being exploited.

There is no bug bounty.

## What counts here

This connector holds database credentials for an SAP system and issues SQL
against it. The credentials a HANA reader is given usually see far more than
the one table a pipeline was written for, so the blast radius of a defect here
is the ERP rather than the pipeline.

In scope, and taken seriously:

- **SQL injection through `location`.** It becomes part of `SELECT * FROM …`
  and no dialect has a placeholder for an identifier, so each part is sent as
  a quoted identifier with its quotes doubled. A way to make a location
  become anything other than one or two identifiers is a vulnerability. The
  tests assert against `statement()` directly, because a test through `Open`
  can pass while the injection reaches the server.
- **Credential disclosure.** The password is handed to go-hdb's connector and
  never put in a string by this package; every error leaving it is still
  scrubbed of the password and each URL-escaped form of it, because what a
  driver echoes is not knowable from here.
- **TLS downgrade.** TLS is always on and verified unless
  `tls_skip_verify: "true"` says otherwise, which is warned on every session
  with `transport=tls-unverified`. A change that makes plaintext possible,
  verification off by default, or verification off without that warning, is
  a vulnerability.
- **Session exhaustion.** The pool is pinned to one connection. A change that
  lets a pipeline open many is a denial of service against a shared HANA
  instance.
- **Reading beyond what was asked for.** `options.query` is trusted by design,
  but a defect that causes a different statement to run than the contract
  named is in scope.

Out of scope: vulnerabilities in `github.com/SAP/go-hdb` — report those to SAP,
and we will take the fixed version.

## Deployment note

Give the connector's database user `SELECT` on exactly the objects the
pipelines need, and `CATALOG READ` only if people will pick tables from a
list. Nothing in this connector can limit what its credentials can reach, and
a reader granted a broad schema grant will read whatever a contract names.

The password is held by database/sql inside go-hdb's connector for as long as
a source is open, and released at `Close`.
