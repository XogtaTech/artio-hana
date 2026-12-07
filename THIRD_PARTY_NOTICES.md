# Third-party notices

## Direct dependencies

| Module | Version | Licence | Used for |
|---|---|---|---|
| `github.com/SAP/go-hdb` | v1.18.4 | Apache-2.0 | the HANA driver |
| `github.com/xogtatech/artio-connect` | v1.0.0 | Apache-2.0 | the connector contract (Xogta Technologies Limited) |

`go-hdb` is published by SAP SE and implements the SAP HANA SQL Command
Network Protocol natively in Go. It is Apache-2.0, the same licence as this
connector, and brings one dependency of its own — `golang.org/x/text`,
BSD-3-Clause.

That matters more than a licence table usually does. The alternative route to
HANA from Go is the SAP HANA client's C library through cgo, which is
proprietary, separately licensed, and cannot be redistributed in an open
connector. An Apache-2.0 HANA connector is possible only because SAP published
a native driver under a permissive licence.

## Trademarks

SAP, SAP HANA and S/4HANA are trademarks of SAP SE. Their use here names the
system this connector reads and does not imply affiliation or endorsement.

## What this file is not

A transitive audit. `go mod graph` is the authority on the full set.
