"""Run from server. Verify the standalone fractional oracle, including all subtests."""
import json, pathlib, subprocess, tempfile
suite = pathlib.Path(__file__).resolve().parent
src = pathlib.Path("internal/core/executor").resolve()
virtual = src / "s5_fractional_test.go"
assert (src / "index_numeric_range_test.go").is_file() and not virtual.exists()
name = "TestS5StoredFractionalDecimalNumeric"
with tempfile.TemporaryDirectory() as tmp:
    overlay = pathlib.Path(tmp) / "overlay.json"
    overlay.write_text(json.dumps({"Replace": {str(virtual): str(suite / "fractional.go.txt")}}))
    res = subprocess.run(["go", "test", "-p", "2", "-overlay", str(overlay), "-race", "-count=3", "-timeout=2m", "-v", "-run", "^"+name+"$", "./internal/core/executor"], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    print(res.stdout, end="")
    if res.returncode or res.stdout.count("--- PASS: "+name+" (") != 3 or res.stdout.count("--- PASS: "+name+"/") != 12:
        raise SystemExit(res.returncode or 1)
