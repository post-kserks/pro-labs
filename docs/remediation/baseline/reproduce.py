"""Run from the audited server directory using Python 3 and Go. No source edits."""
from pathlib import Path
import tempfile, json, subprocess, sys
base = Path(__file__).resolve().parent
root = Path.cwd()
engine = root / 'internal/core/storage/page_engine.go'
assert engine.is_file(), 'Run from pro-labs/server'
review = (base/'review_test.go').read_text()
with tempfile.TemporaryDirectory() as tmp:
    path = Path(tmp)
    overlay = {str(root/'review_test.go'): str(base/'review_test.go')}
    if '--checkpoint' in sys.argv:
        code = engine.read_text()
        marker = '// Step 3: write checkpoint record to WAL'
        assert code.count(marker)==1
        code = code.replace(marker, 'if ReviewPause != nil { ReviewPause() }\n\t'+marker)
        code += '\nvar ReviewPause func()\nfunc(e *PageStorageEngine) ReviewCheckpoint() error { return e.doCheckpoint() }\n'
        (path/'engine.go').write_text(code)
        overlay[str(engine)] = str(path/'engine.go')
        case = review[review.index('func TestReviewCrash'):].replace('TestReviewCrash','TestReviewCheckpoint')
        case = case[:case.index('n := 0')] + """
        a := executor.NewSession(engine, metrics.New(), m, executor.NewBroadcaster())
        a.SetWAL(w)
        a.SetCurrentDatabase("demo")
        insert := func(q string){
            run(t,a,"BEGIN")
            run(t,a,q)
            run(t,a,"COMMIT")
        }
        insert("INSERT INTO items VALUES (1,10)")
        storage.ReviewPause = func(){insert("INSERT INTO items VALUES (2,20)")}
        if err:=engine.ReviewCheckpoint();err!=nil{t.Fatal(err)}
        os.Exit(73)
        """ + case[case.index('t.Fatal("hook missed")'):]
        case = case.replace('len(rows.Rows) != 0','len(rows.Rows) != 2').replace('recovered before second insert','expected both committed rows, recovered')
        (path/'checkpoint_test.go').write_text(review[:review.index('func TestReviewCrash')]+case)
        overlay[str(root/'review_test.go')]=str(path/'checkpoint_test.go')
    file = path/'overlay.json'
    file.write_text(json.dumps({'Replace':overlay}))
    pattern = '^TestReviewCheckpoint$' if '--checkpoint' in sys.argv else '^TestReview'
    if '--compatible' in sys.argv:
        assert '--checkpoint' not in sys.argv, 'Use only one reproduction mode'
        # These six original tests do not depend on the old transaction API,
        # obsolete physical WAL hooks or nested writer scheduling.
        pattern = '^TestReview(Active|Snapshot|IsolationSyntax|Join|Alias|Freshness)$'
    flags = ['-race'] if '--race' in sys.argv else []
    sys.exit(subprocess.call(['go','test',*flags,'-overlay',str(file),'-timeout','120s','-count=3','-run',pattern,'-v','.']))
