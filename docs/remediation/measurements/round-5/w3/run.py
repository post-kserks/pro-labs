"""Run storage or DDL acceptance fixtures with a temporary Go overlay."""

import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile


suite = Path(__file__).resolve().parent
repo = suite.parents[4]
server = repo / "server"
mode = sys.argv[1:]
if not mode:
    fixture = suite / "checkpoint_pinned_order_test.go.txt"
    package = "./internal/core/storage"
    tests = (
        "TestW3PinnedDirtyPageFlushAndEviction",
        "TestW3ReverseXIDCheckpointFailure",
    )
    subtests = [
        f"TestW3ReverseXIDCheckpointFailure/{fault}/reopen_{attempt}"
        for fault in ("pinned_dirty", "pinned_second", "write_page", "wal_sync")
        for attempt in (1, 2)
    ]
elif mode == ["check-ddl"]:
    fixture = suite / "check_ddl_test.go.txt"
    package = "./internal/core/executor"
    tests = ("TestW3CheckExpressionDDLBoundary",)
    subtests = [
        f"TestW3CheckExpressionDDLBoundary/{expression}/{form}"
        for expression in ("length", "cast", "case", "json", "abs")
        for form in ("create", "inline", "alter")
    ] + ["TestW3CheckExpressionDDLBoundary/supported"]
elif mode == ["recovery-fk"]:
    fixture = suite / "recovery_fk_test.go.txt"
    package = "./internal/core/storage"
    tests = (
        "TestW7W8RecoveryFKCaseAlias",
        "TestW7W8RecoveryCompositeFKNull",
        "TestW7W8RecoveryFKLoserUndoneBeforeValidation",
    )
    subtests = [
        f"{test}/reopen_{attempt}" for test in tests for attempt in (1, 2)
    ] + ["TestW7W8RecoveryCompositeFKNull/committed_mixed_parent_pair"]
else:
    raise SystemExit("Usage: run.py [check-ddl|recovery-fk]")
virtual = server / package / fixture.stem
env = dict(
    os.environ,
    GOWORK="off",
    GOMAXPROCS="4",
    GOCACHE="/private/tmp/vaultdb-check-go-cache",
    GOMEMLIMIT="3GiB",
    GOGC="100",
)


def fingerprint():
    return subprocess.check_output(
        ["python3", str(repo / "docs/performance/fingerprint.py")], text=True
    ).strip()


if virtual.exists():
    raise SystemExit(f"Refusing to replace an existing source file: {virtual}")
before = fingerprint()
print(f"source before: {before}", flush=True)
print(f"fixture SHA256: {hashlib.sha256(fixture.read_bytes()).hexdigest()}", flush=True)
print(subprocess.check_output(["go", "version"], cwd=server, env=env, text=True).strip(), flush=True)
with tempfile.TemporaryDirectory(prefix="vaultdb-w3-overlay-") as directory:
    overlay = Path(directory) / "overlay.json"
    overlay.write_text(json.dumps({"Replace": {str(virtual): str(fixture)}}))
    command = [
        "go", "test", "-p", "2", "-overlay", str(overlay), "-race", "-count=3",
        "-timeout=2m", "-v", "-run", "^(" + "|".join(tests) + ")$",
        package,
    ]
    print(subprocess.list2cmdline(command), flush=True)
    result = subprocess.run(
        command, cwd=server, env=env, stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT, text=True,
    )
    print(result.stdout, end="", flush=True)
after = fingerprint()
print(f"source after: {after}", flush=True)
if result.returncode:
    raise SystemExit(result.returncode)
if before != after:
    raise SystemExit("Server source changed during this run")
for test in (*tests, *subtests):
    if result.stdout.count(f"--- PASS: {test} (") != 3:
        raise SystemExit(f"Missing test repetitions: {test}")
