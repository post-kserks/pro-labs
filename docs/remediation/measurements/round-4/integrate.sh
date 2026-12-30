#!/bin/bash
# Run from server. Use a fresh output directory for each snapshot.
set -eu
dest=$1
mkdir "$dest"
export GOWORK=off GOMAXPROCS=4 GOMEMLIMIT=3GiB GOGC=100
fingerprint(){ python3 ../docs/performance/fingerprint.py; }
manifest(){ find . -name '*.go' -type f -print | LC_ALL=C sort | xargs shasum -a 256 | shasum -a 256; }
fingerprint > "$dest/before.txt"
manifest > "$dest/all-go-before.txt"
{ date -u; git -c core.fsmonitor=false rev-parse HEAD; go version; go env GOARCH GOOS CGO_ENABLED; sw_vers; sysctl hw.memsize hw.ncpu machdep.cpu.brand_string; pmset -g therm; pmset -g batt | head -2 | sed -E 's/ \(id=[0-9]+\)//'; } > "$dest/env.txt"
fail=0
run(){
 local name=$1 rc=0
 shift
 printf '%s start %s\n' "$(date -u '+%H:%M:%S')" "$name" >> "$dest/status.txt"
 printf '%q ' "$@" | sed 's/ $//' > "$dest/$name.cmd"
 "$@" > "$dest/$name.log" 2>&1 || rc=$?
 printf '%s end %s exit=%d\n' "$(date -u '+%H:%M:%S')" "$name" "$rc" >> "$dest/status.txt"
 [ "$rc" = 0 ] || fail=1
 fingerprint > "$dest/$name.fingerprint"
 cmp "$dest/before.txt" "$dest/$name.fingerprint" || exit 2
}
run vet go vet -p 2 ./...
run ordinary go test -p 2 -count=1 -timeout=8m ./...
run race go test -p 2 -race -short -count=1 -timeout=8m ./...
run chaos go test -p 2 -tags chaos -count=3 -run '^TestChaosCrashRecovery$' -v -timeout=2m ./cmd/vaultdb-server
run compatibility python3 ../docs/remediation/baseline/compatibility.py
run reproduce python3 ../docs/remediation/baseline/reproduce.py --compatible --race
run diff git -c core.fsmonitor=false diff --check
run format gofmt -l .
if [ -s "$dest/format.log" ]; then fail=1; fi
manifest > "$dest/all-go-after.txt"
cmp "$dest/all-go-before.txt" "$dest/all-go-after.txt"
echo FINGERPRINT_MATCH >> "$dest/status.txt"
cat "$dest/status.txt"
exit "$fail"
