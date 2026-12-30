#!/bin/bash
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
server="$(cd "$here/../../../../../server" && pwd)"
overlay="$(mktemp "${TMPDIR:-/tmp}/vaultdb-s5-overlay.XXXXXX")"
trap 'rm -f "$overlay"' EXIT
python3 - "$server" "$here" "$overlay" <<'PY'
import json, os, sys
server, here, dest = sys.argv[1:]
with open(dest, 'w') as f:
    json.dump({'Replace': {os.path.join(server, 'internal/core/executor/s5_overlay_test.go'): os.path.join(here, 'fixture.go.txt')}}, f)
PY
cd "$server"
export GOMAXPROCS=4 GOWORK=off GOCACHE=/private/tmp/vaultdb-check-go-cache
go test -p 2 -count=1 -timeout=3m -v -overlay "$overlay" -run '^TestS5(IndependentExtra|CoveredRangeFallback)$' ./internal/core/executor
