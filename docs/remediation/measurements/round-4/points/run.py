"""SQL point latency and actual work, run from server after the main matrix."""
import json, os, pathlib, subprocess, tempfile, time
directory=pathlib.Path(__file__).resolve().parent
src=pathlib.Path('internal/core/storage').resolve()
assert (src/'performance_audit_test.go').is_file()
virtual=src/'point_work_acceptance_test.go'
assert not virtual.exists()
with tempfile.TemporaryDirectory() as tmp:
    overlay=pathlib.Path(tmp)/'overlay.json'
    overlay.write_text(json.dumps({'Replace':{str(virtual):str(directory/'points.go.txt')}}))
    binary=pathlib.Path(tmp)/'audit'
    subprocess.run(['go','test','-p','2','-overlay',str(overlay),'-c','-o',str(binary),'./internal/core/storage'],check=True)
    for n in (10000,100000,1000000):
        time.sleep(5)
        name='TestRoundFourPointWork'
        dst=directory/f'{n}.txt'
        with dst.open('x') as out:
            subprocess.run([str(binary),'-test.run','^'+name+'$','-test.v','-test.timeout=8m'],env=dict(os.environ,AUDIT_N=str(n)),stdout=out,stderr=subprocess.STDOUT,check=True)
        assert '--- PASS: '+name+' (' in dst.read_text()
        print('PASS',n,flush=True)
