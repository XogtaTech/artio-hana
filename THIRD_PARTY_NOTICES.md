# Third-party notices

## Direct dependencies

| Module | Version | Licence | Used for |
|---|---|---|---|
| `github.com/SAP/go-hdb` | v1.18.4 | Apache-2.0 | the HANA driver |
| `github.com/xogtatech/artio-connect` | v1.3.1-0.20261220145733-48e4077ca250 | Apache-2.0 | the connector contract (Xogta Technologies Limited) |

`go-hdb` is published by SAP SE and implements the SAP HANA SQL Command
Network Protocol natively in Go. Its code is Apache-2.0, the same licence as
this connector, and it brings one dependency of its own — `golang.org/x/text`,
BSD-3-Clause. Using it means no cgo and no proprietary SAP client library in
the build.

## SAP's terms for API calls to SAP products

The Apache-2.0 licence covers go-hdb's code. It does not cover the use of SAP
products through it. go-hdb's
[`REUSE.toml`](https://github.com/SAP/go-hdb/blob/v1.18.4/REUSE.toml)
(`SPDX-PackageComment`, v1.18.4) says:

> API Calls to External Products are not licensed under the open source
> license that governs this project. […] If you have a valid license agreement
> with SAP for the use of a particular SAP External Product, then you may make
> use of any API Calls included in this project’s code for that SAP External
> Product, subject to the terms of such license agreement. If you do not have a
> valid license agreement for the use of a particular SAP External Product,
> then you may only make use of any API Calls in this project for that SAP
> External Product for your internal, non-productive and non-commercial test
> and evaluation of such API Calls. Nothing herein grants you any rights to use
> or access any SAP External Product, or provide any third parties the right to
> use of access any SAP External Product, through API Calls.

So this connector's use against SAP HANA is governed by your agreement with
SAP; without one, it is limited to internal, non-productive, non-commercial
test and evaluation. Production use requires your own SAP licence. SAP HANA
express edition, which the live tests run against
(`testdata/hana-express/`), is itself licensed for development and testing
only.

## Trademarks

SAP, SAP HANA and S/4HANA are trademarks of SAP SE. Their use here names the
system this connector reads and does not imply affiliation or endorsement.

## What this file is not

A transitive audit. `go mod graph` is the authority on the full set.
