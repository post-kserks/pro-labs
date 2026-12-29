#!/bin/bash
# Run from any directory on macOS. No shared production data or Go workspace sync.
set -euo pipefail
cd "$(dirname "$0")/../../server"
unset AUDIT_N AUDIT_SMOKE AUDIT_PROFILE AUDIT_IO
export GOWORK=off GOGC=100 GOMEMLIMIT=3GiB GOMAXPROCS=4
mode=${1:-all}
case "$mode" in all|extra|matrix|bench|contrasts|profiles|pool|wire|io|mixed) ;; *) echo "Use all, extra, matrix, bench, contrasts, profiles, pool, wire, io or mixed" >&2; exit 2;; esac
if [[ -z "${OUT:-}" ]]; then OUT=$(mktemp -d "${TMPDIR:-/tmp}/vaultdb-perf.XXXXXXXX"); fi
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
D=$(mktemp -d "${TMPDIR:-/tmp}/vaultdb-tools.XXXXXXXX")
echo "Results $OUT"
echo "Test binaries and raw profiles $D"
capture_env() {
 date -u
 sysctl hw.memsize hw.ncpu machdep.cpu.brand_string
 sw_vers
 go version
 go env GOARCH GOOS CGO_ENABLED
 pmset -g therm || true
 pmset -g batt | head -2 | sed -E 's/ \(id=[0-9]+\)//'
 sysctl vm.swapusage
 df -h /private/tmp
}
capture_env > "$OUT/session.log" 2>&1
python3 ../docs/performance/fingerprint.py > "$OUT/before.txt"
if [[ "$mode" != pool && "$mode" != wire ]]; then
 /usr/bin/time -l go test -c -o "$D/audit" ./internal/core/storage > "$OUT/compile.log" 2>&1
fi
if [[ "$mode" == all || "$mode" == matrix ]]; then
 for n in 10000 100000 1000000; do
  sleep 8
  date -u
  pmset -g therm || true
  sysctl vm.swapusage
  echo START "$n"
  AUDIT_N=$n /usr/bin/time -l "$D/audit" -test.run '^TestPerformanceAudit$' -test.v -test.timeout=18m
 done > "$OUT/matrix.log" 2>&1
fi
if [[ "$mode" == all || "$mode" == extra || "$mode" == contrasts ]]; then
 for n in 10000 100000; do
  sleep 5
  AUDIT_N=$n /usr/bin/time -l "$D/audit" -test.run '^TestPerformanceContrasts$' -test.v -test.timeout=5m
 done > "$OUT/contrasts.log" 2>&1
fi
if [[ "$mode" == all || "$mode" == extra || "$mode" == bench ]]; then
 sleep 5
 AUDIT_N=10000 "$D/audit" -test.run '^$' -test.bench '^BenchmarkAudit$' -test.benchmem -test.benchtime=300ms -test.count=3 > "$OUT/bench.log" 2>&1
fi
if [[ "$mode" == all || "$mode" == extra || "$mode" == profiles ]]; then
 sleep 5
 AUDIT_N=100000 AUDIT_PROFILE="$D" "$D/audit" -test.run '^TestPerformanceAudit$' -test.v -test.timeout=5m > "$OUT/profile.log" 2>&1
 for task in point group_sort update; do
  go tool pprof -top -nodecount=30 "$D/audit" "$D/${task}_cpu.pb" > "$OUT/${task}_cpu.txt"
  go tool pprof -top -cum -nodecount=35 "$D/audit" "$D/${task}_cpu.pb" > "$OUT/${task}_cum.txt"
  go tool pprof -top -alloc_space -nodecount=30 -base "$D/${task}_base.pb" "$D/audit" "$D/${task}_alloc.pb" > "$OUT/${task}_alloc.txt"
  go tool pprof -top -inuse_space -nodecount=25 "$D/audit" "$D/${task}_live.pb" > "$OUT/${task}_live.txt"
 done
 for kind in block mutex; do
  go tool pprof -top -nodecount=30 "$D/audit" "$D/parallel_${kind}.pb" > "$OUT/parallel_${kind}.txt"
 done
fi
if [[ "$mode" == all || "$mode" == extra || "$mode" == pool ]]; then
 go test -c -o "$D/pool" ./internal/pool
 AUDIT_N=1 /usr/bin/time -l "$D/pool" -test.run '^TestPerformanceAuditSessionSweeperSpin$' -test.v -test.timeout=15s -test.cpuprofile="$D/pool.pb" > "$OUT/pool.log" 2>&1
 go tool pprof -top -nodecount=25 "$D/pool" "$D/pool.pb" > "$OUT/pool_cpu.txt"
fi
if [[ "$mode" == all || "$mode" == extra || "$mode" == wire ]]; then
 AUDIT_N=1 go test -count=1 -v -timeout=30s ./internal/protocol/pgwire -run '^TestPerformanceAuditDataRowWrites$' > "$OUT/wire.log" 2>&1
fi
if [[ "$mode" == all || "$mode" == io ]]; then
 AUDIT_N=100000 python3 ../docs/performance/io_probe.py "$D/audit" > "$OUT/darwin.csv" 2> "$OUT/darwin.log"
fi
if [[ "$mode" == all || "$mode" == mixed ]]; then
 AUDIT_N=100000 "$D/audit" -test.run '^TestPerformanceMixed$' -test.v -test.timeout=3m > "$OUT/mixed.log" 2>&1
fi
capture_env > "$OUT/after-env.log" 2>&1
python3 ../docs/performance/fingerprint.py > "$OUT/after.txt"
cmp "$OUT/before.txt" "$OUT/after.txt"
if [[ "$mode" == all ]]; then python3 ../docs/performance/summarize.py "$OUT"; fi
echo "Completed $mode"
