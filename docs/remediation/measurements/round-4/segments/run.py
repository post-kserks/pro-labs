"""From server: run the unchanged engine with the opt-in 1 GiB regression."""
import json, os, pathlib, subprocess, tempfile
suite = pathlib.Path(__file__).resolve().parent
src = pathlib.Path("internal/core/storage").resolve()
assert (src / "page_engine.go").is_file()
virtual = src / "segment_boundary_acceptance_test.go"
assert not virtual.exists()
with tempfile.TemporaryDirectory() as tmp:
    overlay = pathlib.Path(tmp) / "overlay.json"
    overlay.write_text(json.dumps({"Replace": {str(virtual): str(suite / "segment_boundary_test.go.txt")}}))
    name = "TestSegmentBoundaryCheckpointAndRewrite"
    result = subprocess.run(["go","test","-p","2","-overlay",str(overlay),"-count=1","-timeout=8m","-v","-run","^"+name+"$","./internal/core/storage"], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    print(result.stdout, end="")
    if result.returncode or "--- PASS: "+name+" (" not in result.stdout:
        raise SystemExit(result.returncode or 1)
