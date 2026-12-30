"""Run from server. Include both SQL overlays and the original range regression."""
import json, pathlib, subprocess, sys, tempfile
suite = pathlib.Path(__file__).resolve().parent
src = pathlib.Path("internal/core/executor").resolve()
assert (src / "index_numeric_range_test.go").is_file()
mapping = {str(src / ("s5_"+name+"_test.go")): str(suite/(name+".go.txt")) for name in ("fixture","types")}
assert not any(pathlib.Path(k).exists() for k in mapping)
with tempfile.TemporaryDirectory() as tmp:
    overlay = pathlib.Path(tmp) / "overlay.json"
    overlay.write_text(json.dumps({"Replace":mapping}))
    res = subprocess.run(["go","test","-p","2","-overlay",str(overlay),*sys.argv[1:],"-timeout=4m","-v","-run","^Test(S5.*|IndexNumericRangeMatchesScan)$","./internal/core/executor"],stdout=subprocess.PIPE, stderr=subprocess.STDOUT,text=True)
    print(res.stdout,end="")
    if res.returncode or res.stdout.count("--- PASS: Test") < 4:
        raise SystemExit(res.returncode or 1)
