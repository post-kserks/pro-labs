#!/usr/bin/env bash
set -euo pipefail

# Usage: benchstat-gate.sh old.txt new.txt [threshold_pct]
# Exit 0 if OK, 1 for a regression, or 2 for an invalid comparison.

if [ "$#" -lt 2 ] || [ "$#" -gt 3 ]; then
  echo "Usage: $0 old.txt new.txt [threshold_pct]" >&2
  exit 2
fi

old="$1"
new="$2"
threshold="${3:-10}"

for input in "$old" "$new"; do
  if [ ! -f "$input" ]; then
    echo "ERROR: Benchmark file not found: $input" >&2
    exit 2
  fi
done

if ! command -v python3 >/dev/null; then
  echo 'ERROR: python3 is required to read the benchstat report' >&2
  exit 2
fi

if ! command -v benchstat >/dev/null; then
  if ! go_path=$(go env GOPATH); then
    exit 2
  fi
  export PATH="$PATH:$go_path/bin"
  if ! command -v benchstat >/dev/null; then
    echo 'Installing benchstat...'
    if ! go install golang.org/x/perf/cmd/benchstat@v0.0.0-20261009192801-be2c69fb417e; then
      exit 2
    fi
  fi
fi

work=$(mktemp -d) || exit 2
trap 'rm -rf "$work"' EXIT
printf '=== Benchstat Comparison ===\nOld: %s\nNew: %s\nRegression threshold: %s%%\n\n' \
  "$old" "$new" "$threshold"

status=0
benchstat -format csv "baseline=$old" "candidate=$new" \
  > "$work/report.csv" 2> "$work/diagnostics" || status=$?
cat "$work/report.csv"
cat "$work/diagnostics" >&2
if [ "$status" -ne 0 ]; then
  echo "ERROR: benchstat exited with status $status" >&2
  exit 2
fi

python3 "$(dirname "$0")/benchstat-gate.py" "$threshold" "$work/report.csv" "$work/diagnostics"
