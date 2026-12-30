"""Run from server. Overlay only, without modifying Go sources."""

import hashlib
import json
import os
import pathlib
import subprocess
import sys
import tempfile


suite = pathlib.Path(__file__).resolve().parent
root = pathlib.Path.cwd()
overlay = {
    str(root / path): str(suite / fixture)
    for path, fixture in {
        "internal/testutil/round_five_off.go": "wal.go.txt",
        "round_five_off_test.go": "embedded.go.txt",
        "internal/httpserver/round_five_off_test.go": "http.go.txt",
        "internal/protocol/pgwire/round_five_off_test.go": "pgwire.go.txt",
    }.items()
}
assert (root / "vaultdb.go").is_file() and all(not pathlib.Path(path).exists() for path in overlay)
assert set(sys.argv[1:]) <= {"--extended-set"}
probe = "--extended-set" in sys.argv[1:]
env = dict(os.environ, GOMAXPROCS="4", GOWORK="off", GOCACHE="/private/tmp/vaultdb-check-go-cache", GOMEMLIMIT="3GiB", GOGC="100")
pattern = "^TestRoundFivePGWireExtendedOffSet$" if probe else "^TestRoundFive(Embedded|HTTP|PGWire)Off$"
packages = ["./internal/protocol/pgwire"] if probe else [".", "./internal/httpserver", "./internal/protocol/pgwire"]


def fingerprint():
    return subprocess.check_output([sys.executable, "../docs/performance/fingerprint.py"], text=True).strip()


before = fingerprint()
print("HEAD", subprocess.check_output(["git", "-c", "core.fsmonitor=false", "rev-parse", "HEAD"], text=True).strip())
print("Go", subprocess.check_output(["go", "version"], env=env, text=True).strip())
print("before", before)
for path in sorted([*map(pathlib.Path, overlay.values()), pathlib.Path(__file__).resolve()]):
    print(hashlib.sha256(path.read_bytes()).hexdigest(), path.name)
with tempfile.TemporaryDirectory() as tmp:
    manifest = pathlib.Path(tmp) / "overlay.json"
    manifest.write_text(json.dumps({"Replace": overlay}))
    command = ["go", "test", "-p", "2", "-overlay", str(manifest), "-race", "-count=3", "-timeout=3m", "-v", "-run", pattern, *packages]
    print("command", *command, flush=True)
    run = subprocess.run(command, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    print(run.stdout, end="")
after = fingerprint()
print("after", after)
print("go test exit", run.returncode)
if before != after:
    raise SystemExit("source fingerprint changed during test")
if run.returncode:
    raise SystemExit(run.returncode)
tests = ("Embedded", "HTTP", "PGWire") if not probe else ("PGWireExtendedOffSet",)
for label in tests:
    name = f"TestRoundFive{label}" + ("" if probe else "Off")
    if run.stdout.count(f"--- PASS: {name} (") != 3:
        raise SystemExit(f"wrong PASS count for {name}")
