#!/bin/bash
# From server. Makefile and source snapshot only, no user data or shared build.
set -euo pipefail
out=$1
tmp=$(mktemp -d)
mkdir -p "$tmp/server"
cp ../Makefile ../VERSION "$tmp"
cp go.mod go.sum "$tmp/server"
find . -name '*.go' -type f -print0 | tar -cf - --null -T - | tar -xf - -C "$tmp/server"
python3 ../docs/performance/fingerprint.py > "$out/build-before.txt"
(cd "$tmp" && make build && shasum -a 256 build/vaultdb-server) > "$out/build.log" 2>&1
python3 ../docs/performance/fingerprint.py > "$out/build-after.txt"
cmp "$out/build-before.txt" "$out/build-after.txt"
VAULTDB_R1_BINARY="$tmp/build/vaultdb-server" python3 "$out/smoke.py"
