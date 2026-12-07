#!/bin/sh
# Remove the HANA Express container and everything it wrote.
set -eu
name=artio-hana-express
docker rm -f "$name" 2>/dev/null || true
rm -rf "$HOME/.artio-hana-express"
echo "removed $name and $HOME/.artio-hana-express"
