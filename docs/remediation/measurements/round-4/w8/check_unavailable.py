"""Run from server. Requires no access to an existing database."""
import json, pathlib, subprocess, tempfile
suite=pathlib.Path(__file__).resolve().parent
src=pathlib.Path('internal/core/storage').resolve()
assert (src/'recovery_restart_test.go').is_file()
virtual=src/'unavailable_acceptance_test.go'
assert not virtual.exists()
with tempfile.TemporaryDirectory() as d:
    overlay=pathlib.Path(d)/'overlay.json'
    overlay.write_text(json.dumps({'Replace':{str(virtual):str(suite/"unavailable.go.txt")}}))
    name='TestUnavailableRecoveryFiles'
    result=subprocess.run(['go','test','-p','2','-overlay',str(overlay),'-race','-count=3','-timeout=90s','-v','-run','^'+name+'$','./internal/core/storage'],stdout=subprocess.PIPE, stderr=subprocess.STDOUT,text=True)
    print(result.stdout,end="")
    if result.returncode or result.stdout.count('--- PASS: '+name+' (')!=3:
        raise SystemExit(result.returncode or 1)
