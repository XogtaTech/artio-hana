#!/bin/sh
# Remove the HANA Express container and everything it wrote.
set -eu
name=artio-hana-express
docker rm -f "$name" 2>/dev/null || true
# hana/ belongs to the container's user (up.sh says why), so it is removed
# from a container too.
if [ -d "$HOME/.artio-hana-express/hana" ]; then
	docker run --rm -v "$HOME/.artio-hana-express:/d" alpine rm -rf /d/hana
fi
rm -rf "$HOME/.artio-hana-express"
echo "removed $name and $HOME/.artio-hana-express"
