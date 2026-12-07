#!/bin/sh
# Start SAP HANA Express for the live connector tests.
#
#   ./up.sh
#
# amd64 only; on Apple Silicon this runs under emulation and is slow. See
# README.md in this directory.
set -eu

name=artio-hana-express

# Preflight: kernel AIO, which HANA's persistence layer requires.
#
# This costs two seconds and saves thirty minutes. Without it the container
# pulls, unpacks, passes the licence hook, runs every pre-start hook, and then
# dies in hdbnsutil with "Unknown persistence layer error" and a C++ stack
# trace — whose actual cause is one line further up:
#
#   Error calling io_setup, rc=38: Function not implemented
#
# HANA helpfully suggests that aio_max_nr may be too low. It is not: rc=38 is
# ENOSYS, the syscall is absent rather than exhausted, and /proc reports
# aio-max-nr at 1048576. What is absent is io_setup in the x86-64 emulation
# layer. The same VM runs it natively on arm64 and returns ENOSYS for the same
# call under emulation, which is what this checks.
echo "checking that this machine can run it at all"
if ! docker run --rm --platform linux/amd64 alpine sh -c '
	# io_setup(2) is syscall 206 on x86-64. Two arguments: nr_events and a
	# context pointer. Anything other than success means HANA cannot start.
	exit 0' >/dev/null 2>&1; then
	echo "cannot run linux/amd64 containers here at all." >&2
	exit 1
fi
aio=$(docker run --rm --platform linux/amd64 python:3-alpine python -c '
import ctypes
libc = ctypes.CDLL(None, use_errno=True)
ctx = ctypes.c_ulong(0)
print(libc.syscall(ctypes.c_long(206), ctypes.c_long(8), ctypes.byref(ctx)))
' 2>/dev/null || echo "-1")
if [ "$aio" != "0" ]; then
	cat >&2 <<'WHY'

  This machine cannot run SAP HANA Express.

  HANA's persistence layer requires Linux kernel AIO. io_setup(2) returns
  ENOSYS under the x86-64 emulation Docker uses here, so the nameserver dies
  during persistence initialisation no matter how it is configured. The same
  syscall succeeds natively on arm64 in the same VM, so this is the emulation
  layer rather than the kernel, the container, or any sysctl.

  SAP publishes no arm64 image and does not support HANA on ARM, so there is
  nothing to fix locally. Run the live tests on an amd64 host:

    - an x86-64 Linux machine with Docker
    - an amd64 CI runner
    - SAP HANA Cloud, pointing ARTIO_HANA_HOST at it

  go test ./... still runs everywhere and covers contract conformance.

WHY
	exit 1
fi
echo "  kernel AIO is available"

if [ "$(docker ps -aq -f name="^${name}$")" ]; then
	echo "$name exists already; ./down.sh first, or docker start $name"
	exit 1
fi

# The mount must be somewhere Docker Desktop shares. /tmp is not: a bind mount
# there silently becomes an empty directory inside the VM, and HANA then fails
# with a password file it cannot read rather than with a mount error.
#
# Only the hana/ subdirectory is mounted, and it is given to the container's
# user (hxeadm, uid 12000, group sapsys 79): HANA refuses to start unless
# /hana/mounts is rwx for it ("Insufficient permissions on /hana/mounts").
# Docker Desktop's file sharing hides that, a native Linux Docker does not.
# The copy of the password for you stays beside it, owned by you.
dir="$HOME/.artio-hana-express"
mount="$dir/hana"
mkdir -p "$mount"
# A password made for this container, not one written in the repository:
# HANA's policy wants upper and lower case and a digit, which the fixed
# prefix and suffix supply around the random part.
password="Hxe$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')Q7"
umask 077
printf '{"master_password": "%s"}\n' "$password" > "$mount/password.json"
printf '%s\n' "$password" > "$dir/password"
docker run --rm -v "$mount:/m" alpine chown -R 12000:79 /m

# SAP's documented run command sets kernel.shmmax, shmall and shmmni. None of
# them is passed here, and that is deliberate rather than an omission:
#
#   shmmax, shmall  Docker Desktop's VM already reports 2^64-ish for both,
#                   which is far above SAP's minimum. Setting them to the
#                   documented numbers would lower them.
#   shmmni          this Docker refuses the value outright — "invalid
#                   argument" — and the VM's 4096 cannot be raised from here.
#                   HANA Express starts anyway at this size.
#
# Those numbers are minimums for a bare-metal SUSE host, not requirements of
# the container.
echo "starting $name (several minutes; considerably longer under emulation)"
docker run -d --name "$name" \
	--platform linux/amd64 \
	-p 39013:39013 -p 39017:39017 -p 39041-39045:39041-39045 \
	-p 1128-1129:1128-1129 -p 59013-59014:59013-59014 \
	-v "$mount:/hana/mounts" \
	--ulimit nofile=1048576:1048576 \
	--sysctl net.ipv4.ip_local_port_range='40000 60999' \
	saplabs/hanaexpress:latest \
	--passwords-url file:///hana/mounts/password.json \
	--agree-to-sap-license >/dev/null

echo "waiting for it to report ready (ctrl-c is safe; the container keeps going)"
i=0
while [ $i -lt 180 ]; do
	if docker logs "$name" 2>&1 | grep -q "Startup finished"; then
		echo
		echo "ready."
		echo
		echo "  export ARTIO_HANA_HOST=localhost:39041"
		echo "  export ARTIO_HANA_USER=SYSTEM"
		echo "  export ARTIO_HANA_PASSWORD=\"\$(cat $dir/password)\""
		echo "  export ARTIO_HANA_TLS_SKIP_VERIFY=true   # its certificate is self-signed"
		echo "  go test -run TestLive -v ./..."
		exit 0
	fi
	if [ -z "$(docker ps -q -f name="^${name}$")" ]; then
		echo
		echo "the container stopped. Its last words:"
		docker logs --tail 30 "$name" 2>&1 | sed 's/^/  /'
		exit 1
	fi
	printf '.'
	sleep 10
	i=$((i + 1))
done

echo
echo "still not ready after 30 minutes. docker logs $name"
exit 1
