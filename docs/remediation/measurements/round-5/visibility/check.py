"""From server. Inject a checkpoint test bridge and a one-buffer-page SQL test."""
import json, pathlib, subprocess, sys, tempfile
suite=pathlib.Path(__file__).resolve().parent
src=pathlib.Path('internal/core').resolve()
mapping={str(src/'storage/round_four_bridge.go'):str(suite/'bridge.go.txt'),
         str(src/'executor/commands/tx/round_four_mixed_test.go'):str(suite/'mixed.go.txt')}
assert all(not pathlib.Path(k).exists() for k in mapping)
with tempfile.TemporaryDirectory() as tmp:
    overlay=pathlib.Path(tmp)/'overlay.json'
    overlay.write_text(json.dumps({'Replace':mapping}))
    res=subprocess.run(['go','test','-p','2','-overlay',str(overlay),*sys.argv[1:],'-timeout=4m','-v','-run','^Test(RoundFiveReadDuringCommit|RoundFourMixedCrash|ReviewCrash|AtomicMixedWrites|AtomicTriggerFailure|CheckpointWriterCrash|CheckpointerWorkerFlushBatch|CheckpointerWorkerStartStopThreadSafe|CheckpointCatalogFailureRetainsWAL)$','./internal/core/executor/commands/tx','./internal/core/storage'],stdout=subprocess.PIPE,stderr=subprocess.STDOUT,text=True)
    print(res.stdout,end="")
    if res.returncode or '--- PASS: TestRoundFiveReadDuringCommit (' not in res.stdout or '--- PASS: TestRoundFourMixedCrash (' not in res.stdout:
        raise SystemExit(res.returncode or 1)
