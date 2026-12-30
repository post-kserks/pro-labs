"""From server. Run against a single immutable Go source fingerprint."""
import json, pathlib, subprocess, tempfile
suite=pathlib.Path(__file__).resolve().parent
src=pathlib.Path('internal/core/executor').resolve()
virtual=src/'local_acceptance_test.go'
assert (src/'sql_remediation_test.go').is_file() and not virtual.exists()
names=['RoundFourJoinMetadata','RoundFourCacheBoundaries','JoinOrderAfterAnalyze','SelectBypassesResultCache','SelectFreshAcrossSessions','TransactionCleanupAcrossRollbackCloseAndReset','BeginTimesOutWhilePublicationIsBlocked','CommitConflictDetected','RLSActionAndRole']
with tempfile.TemporaryDirectory() as d:
    overlay=pathlib.Path(d)/'overlay.json'
    overlay.write_text(json.dumps({'Replace':{str(virtual):str(suite/"sql.go.txt")}}))
    result=subprocess.run(['go','test','-p','2','-overlay',str(overlay),'-race','-count=3','-timeout=3m','-v','-run','^Test('+'|'.join(names)+')$','./internal/core/executor'],stdout=subprocess.PIPE, stderr=subprocess.STDOUT,text=True)
    print(result.stdout,end="")
    if result.returncode:
        raise SystemExit(result.returncode)
    for name in names:
        assert result.stdout.count('--- PASS: Test'+name+' (')==3, name
