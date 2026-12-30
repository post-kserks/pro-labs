import json, pathlib, sys, tempfile, subprocess
suite = pathlib.Path(__file__).resolve().parent
virtual = pathlib.Path("internal/protocol/pgwire/bind_nested_dml_test.go").resolve()
assert not virtual.exists()
with tempfile.TemporaryDirectory() as work:
    overlay = pathlib.Path(work)/"overlay.json"
    overlay.write_text(json.dumps({"Replace":{str(virtual):str(suite/"query.go.txt")}}))
    subprocess.run(["go","test","-p","2","-overlay",str(overlay),"-v","-timeout=90s","-run","^TestBoundDMLMatchesLiteral$",*sys.argv[1:],"./internal/protocol/pgwire"],check=True)
