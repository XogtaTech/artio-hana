# Testing against a real SAP HANA

`go test ./...` proves contract conformance against a scripted
`database/sql` driver. It cannot prove that HANA behaves as the stub does —
the wire protocol, the DSN as go-hdb parses it, and HANA's own type names all
sit past where a stub can reach. This directory starts a real one.

## What you need

SAP HANA Express Edition, free for up to 32 GB of data, on Docker. Roughly
8 GB of memory given to Docker and 10 GB of disk.

**An amd64 host. Apple Silicon will not work, and cannot be made to.**

That is stronger than the usual "unsupported". `up.sh` checks for it and
refuses in about two seconds, rather than letting the container spend half an
hour arriving at the same conclusion.

## Why Apple Silicon cannot run it

The image is amd64 only — SAP publishes no arm64 build. Under Docker
Desktop's x86-64 emulation the container starts, passes the licence hook, runs
every pre-start hook, and then dies initialising persistence:

```
Error calling io_setup, rc=38: Function not implemented
...
error: Unknown persistence layer error
```

HANA's own trace suggests the kernel parameter `aio_max_nr` may be too low.
It is not, and following that hint is a dead end: rc=38 is `ENOSYS`, meaning
the syscall is **absent** rather than exhausted, and `/proc/sys/fs/aio-max-nr`
reports 1048576.

What is absent is `io_setup(2)` — Linux kernel AIO, which HANA's persistence
layer requires — from the x86-64 emulation layer. The same VM, same kernel,
same `aio-max-nr`:

| container | `io_setup(2)` |
|---|---|
| `--platform linux/arm64` | returns 0 |
| `--platform linux/amd64` | `ENOSYS` |

So it is the emulation, not the kernel, not the container, and not any
sysctl. No configuration fixes it.

## Where to run the live tests instead

- an x86-64 Linux machine with Docker
- an amd64 CI runner
- SAP HANA Cloud, with `ARTIO_HANA_HOST` pointed at it

`go test ./...` runs everywhere and covers contract conformance; only
`TestLive*` needs a server.

## Start it

```sh
./up.sh
```

Then, once it reports ready — several minutes the first time:

```sh
export ARTIO_HANA_HOST=localhost:39041
export ARTIO_HANA_USER=SYSTEM
export ARTIO_HANA_PASSWORD="$(cat ~/.artio-hana-express/password)"
export ARTIO_HANA_TLS_SKIP_VERIFY=true   # its certificate is self-signed
go test -run TestLive -v ./...
```

`./down.sh` removes the container and its volume.

## Why the password is in a file

HANA Express takes its master password from a JSON file mounted into the
container, not from an environment variable, which is the one thing about this
setup that is better than the alternative: an environment variable is visible
in `docker inspect` and in the process table for the life of the container.

`up.sh` makes a new random password each time and writes it, readable only by
you, to `~/.artio-hana-express/`. None is kept in this repository.
