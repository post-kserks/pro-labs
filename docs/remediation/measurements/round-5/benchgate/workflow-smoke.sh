#!/usr/bin/env bash
set -euo pipefail

# Run from the repository root.
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

BENCHGATE_SMOKE_DIR="$work" ruby -ryaml -e '
  standard, nightly = ARGV.map { |path| YAML.load_file(path).fetch("jobs").fetch("benchmark") }
  steps = standard.fetch("steps")
  compare = steps.find { |step| step["id"] == "benchstat" }
  post = steps.find { |step| step["name"] == "Post benchstat comment" }
  fail = steps.find { |step| step["name"] == "Fail unless comparison passed" }
  abort "Missing failure condition" unless fail.fetch("if").include?("steps.benchstat.outputs.outcome != '\''ok'\''")
  abort "Missing nightly gate" unless nightly.fetch("steps").any? { |step| step["run"]&.include?("tools/benchstat-gate.sh") }
  File.write(ENV.fetch("BENCHGATE_SMOKE_DIR") + "/compare.sh", compare.fetch("run"))
  body = post.fetch("with").fetch("script")
  File.write(ENV.fetch("BENCHGATE_SMOKE_DIR") + "/comment.js", "async function main() {\n#{body}\n}\n")
' .github/workflows/benchmark.yml .github/workflows/benchmark-nightly.yml

bash -n "$work/compare.sh"
node --check "$work/comment.js"
printf 'YAML, Bash и JavaScript PASS\n'

sample() {
  for _ in 1 2 3 4 5 6; do
    printf 'BenchmarkWorkflow-4 1000000 %s ns/op 4096 B/op 32 allocs/op\n' "$1"
  done
}

for outcome in ok regression invalid; do
  sample 1000 > "$work/bench-old.txt"
  case "$outcome" in
    ok) sample 1010 ;;
    regression) sample 1250 ;;
    invalid) printf 'BenchmarkBroken-4 12 x ns/op\n' ;;
  esac > "$work/bench-new.txt"
  : > "$work/output"
  (cd server && GITHUB_WORKSPACE="$work" GITHUB_OUTPUT="$work/output" bash -eo pipefail "$work/compare.sh") > "$work/run.log" 2>&1
  test "$(cat "$work/output")" = "outcome=$outcome"
  cmp "$work/run.log" "$work/benchstat-output.txt"
  test "$(grep -c '^=== Benchstat Comparison ===$' "$work/run.log")" = 1
  printf 'Workflow outcome=%s, запуск сравнения один, отчёт совпал с выводом\n' "$outcome"
done
