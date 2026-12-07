# Releasing artio-hana

## Gate

In the checkout that will be tagged:

```sh
CI=1 sh ci/check.sh       # gofmt, vet, build, race tests, mod verify, govulncheck; fails on a replace
```

And against a real HANA, which CI cannot run (HANA express needs an amd64
host with several GB of memory; `testdata/hana-express` starts one):

```sh
ARTIO_HANA_HOST=127.0.0.1:39041 ARTIO_HANA_USER=SYSTEM ARTIO_HANA_PASSWORD=... \
ARTIO_HANA_TLS_SKIP_VERIFY=true go test -run TestLive -count=1 -v ./...
```

Before tagging:

1. `go.mod` requires a tagged `github.com/xogtatech/artio-connect` and has
   no `replace`.
2. Every Go file carries `SPDX-License-Identifier: Apache-2.0`;
   `THIRD_PARTY_NOTICES.md` matches `go.mod`.
3. `CHANGELOG.md` has the entry for the version being tagged. 0.x: options
   and behaviour may still change, and the entry says what did.

## Tag

On `main`, with CI passing on GitHub:

```sh
git tag -a vX.Y.Z -m "artio-hana vX.Y.Z"      # -s instead of -a with a signing key
git push origin vX.Y.Z
GOPROXY=https://proxy.golang.org GOFLAGS=-mod=mod go list -m github.com/xogtatech/artio-hana@vX.Y.Z
```
