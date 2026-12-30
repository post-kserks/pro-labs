#!/usr/bin/env python3
"""Reproduce the CI gate checks using Go benchmark input and real benchstat."""

import argparse
import os
from pathlib import Path
import re
import subprocess
import tempfile


ROOT = Path(__file__).resolve().parents[5]
HEADER = "goos: darwin\ngoarch: arm64\npkg: vaultdb/benchmarks\ncpu: Apple M4\n"
SAMPLES = range(6)


def fixture(name="Select/rows=a,b-4", times=None, memory=4096, allocs=32):
    if times is None:
        times = [1_000] * len(SAMPLES)
    return HEADER + "".join(
        f"Benchmark{name} 1000000 {time} ns/op {memory} B/op {allocs} allocs/op\n"
        for time in times
    ) + "PASS\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--before", metavar="REVISION")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="vaultdb-benchgate-") as directory:
        work = Path(directory)
        gate = ROOT / "tools/benchstat-gate.sh"
        if args.before:
            gate = work / "benchstat-gate.sh"
            gate.write_bytes(subprocess.check_output(
                ["git", "show", f"{args.before}:tools/benchstat-gate.sh"], cwd=ROOT,
            ))

        stable = fixture(times=[1_010] * len(SAMPLES))
        noisy_old = fixture(times=[100, 200, 300, 400, 500, 600]) + fixture(
            name="Scan-4", times=[100, 200, 300, 400, 500, 600],
        )
        noisy_new = fixture(times=[100, 200, 500, 600, 700, 800]) + fixture(
            name="Scan-4", times=[100, 200, 500, 600, 700, 800],
        )
        cases = [
            ("stable", fixture(), stable, 0, "PASS:"),
            ("threshold", fixture(), fixture(times=[1_100] * len(SAMPLES)), 0, "PASS:"),
            ("time-regression", fixture(), fixture(times=[1_250] * len(SAMPLES)), 1, "REGRESSION:"),
            ("bytes-regression", fixture(), fixture(memory=8_192), 1, "REGRESSION:"),
            ("allocs-regression", fixture(), fixture(allocs=40), 1, "REGRESSION:"),
            ("improvement", fixture(), fixture(times=[700] * len(SAMPLES)), 0, "PASS:"),
            ("noise-and-geomean", noisy_old, noisy_new, 0, "+57.14%"),
            ("partial-match", fixture() + fixture(name="OnlyOld-4"), stable, 0, "PASS:"),
            ("no-overlap", fixture(), fixture(name="Other-4"), 2, "comparable benchmark"),
            ("disjoint-units", fixture(), HEADER + "BenchmarkSelect/rows=a,b-4 12 45 bytes_alloc\n", 2, "comparable benchmark"),
            ("metadata-mismatch", fixture(), stable.replace("goarch: arm64", "goarch: amd64"), 2, "comparable benchmark"),
            ("empty-candidate", fixture(), "", 2, "comparable benchmark"),
            ("two-empty-inputs", "", "", 2, "comparable benchmark"),
            ("malformed-only", fixture(), HEADER + "BenchmarkBroken-4 12 x ns/op\n", 2, "benchstat warnings"),
            ("mixed-malformed", fixture(), stable + "BenchmarkBroken-4 12 x ns/op\n", 2, "benchstat warnings"),
            ("zero-to-zero", fixture(allocs=0), fixture(allocs=0), 0, "PASS:"),
            ("zero-to-positive", fixture(allocs=0), fixture(allocs=1), 2, "undefined delta"),
        ]
        failures = 0

        def run_case(name, expected, marker, extra=(), env=None):
            nonlocal failures
            result = subprocess.run(
                ["bash", gate, work / "baseline data.txt", work / "candidate data.txt", *extra],
                cwd=ROOT, env=env, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
            )
            passed = result.returncode == expected and marker in result.stdout
            failures += not passed
            print(f"{name}: expected={expected} actual={result.returncode} {'OK' if passed else 'MISMATCH'}")
            for line in result.stdout.splitlines():
                if (
                    line.startswith(("REGRESSION:", "ERROR:", "FAIL:", "PASS:"))
                    or re.search(r"invalid syntax|\+57\.14%", line)
                    or (name == "noise-and-geomean" and ",~,p=0.396" in line)
                ):
                    print(f"  {line}")

        for name, old, new, expected, marker in cases:
            (work / "baseline data.txt").write_text(old, encoding="utf-8")
            (work / "candidate data.txt").write_text(new, encoding="utf-8")
            run_case(name, expected, marker)

        (work / "baseline data.txt").write_text(fixture(), encoding="utf-8")
        (work / "candidate data.txt").write_text(stable, encoding="utf-8")
        run_case("custom-threshold", 1, "REGRESSION:", extra=("0.5",))
        run_case("invalid-threshold", 2, "threshold must", extra=("nonnumeric",))
        tool = work / "benchstat"
        tool.touch(mode=0o755)
        for name, body, marker in [
            ("tool-failure", "echo failed >&2; exit 42", "benchstat exited with status 42"),
            ("malformed-csv", "echo 'not a CSV report'", "malformed benchstat CSV"),
            ("truncated-comparison", """cat <<'EOF'
,baseline,,candidate,,,
,sec/op,CI,sec/op,CI,vs base,P
Valid-4,1e-06,0%,1e-06,0%,~,p=1.000 n=6
Truncated-4,1e-06,0%,1.4e-06,0%
EOF
""", "malformed benchstat CSV"),
            ("only-geomean", """cat <<'EOF'
,baseline,,candidate,,,
,sec/op,CI,sec/op,CI,vs base,P
geomean,1e-06,,2e-06,,+100.00%,
EOF
""", "comparable benchmark"),
        ]:
            tool.write_text(f"#!/bin/sh\n{body}\n", encoding="utf-8")
            run_case(name, 2, marker, env=dict(os.environ, PATH=f"{work}:{os.environ['PATH']}"))

    return int(failures != 0)


if __name__ == "__main__":
    raise SystemExit(main())
