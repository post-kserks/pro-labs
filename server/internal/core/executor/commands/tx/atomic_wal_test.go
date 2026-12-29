package tx_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vaultdb/internal/core/executor"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
	"vaultdb/internal/core/wal"
)

type journalFile struct {
	*os.File
	onSync      func() error
	beforeWrite func() error
}

func (f *journalFile) Sync() error {
	if f.onSync != nil {
		if err := f.onSync(); err != nil {
			return err
		}
	}
	return f.File.Sync()
}
func (f *journalFile) Write(p []byte) (int, error) {
	if f.beforeWrite != nil {
		if err := f.beforeWrite(); err != nil {
			return 0, err
		}
	}
	return f.File.Write(p)
}

type atomicDB struct {
	engine *storage.PageStorageEngine
	s      *executor.Session
	file   *journalFile
	w      *wal.WAL
}

func openAtomicDB(t *testing.T, dir string) *atomicDB {
	t.Helper()
	path := filepath.Join(dir, "db.wal")
	raw, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f := &journalFile{File: raw}
	w, err := wal.OpenFile(path, f)
	if err != nil {
		t.Fatal(err)
	}
	m := txmanager.NewManager()
	e, err := storage.NewPageStorageEngine(dir, w, m, &storage.StorageOptions{BufferPoolPages: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.RecoverFromWAL(); err != nil {
		t.Fatal(err)
	}
	s := executor.NewSession(e, nil, m, nil)
	s.SetWAL(w)
	s.SetCurrentDatabase("demo")
	return &atomicDB{e, s, f, w}
}
func (d *atomicDB) close(t *testing.T) {
	t.Helper()
	d.s.Close()
	if err := d.engine.Close(); err != nil {
		t.Fatal(err)
	}
}
func (d *atomicDB) seed(t *testing.T) {
	t.Helper()
	if err := d.engine.CreateDatabase("demo"); err != nil {
		t.Fatal(err)
	}
	executor.ExecuteSQL(t, d.s, "CREATE TABLE items (id INT PRIMARY KEY, qty INT)")
	if err := d.engine.CreateIndex("demo", "items", "qty_index", "qty", "BTREE"); err != nil {
		t.Fatal(err)
	}
	if err := d.engine.FinalCheckpoint(); err != nil {
		t.Fatal(err)
	}
}

func (d *atomicDB) run(sql string) error {
	p, err := d.s.Parse(sql)
	if err != nil {
		return err
	}
	_, err = d.s.Execute(p)
	return err
}
func (d *atomicDB) verify(t *testing.T, want string) {
	t.Helper()
	rows, err := d.engine.ReadCurrentRows("demo", "items")
	if err != nil || fmt.Sprint(rows) != want {
		t.Fatalf("rows %v, err %v, want %s", rows, err, want)
	}
	if _, ok := d.engine.GetIndex("demo", "items", "qty_index"); !ok {
		t.Fatal("missing index")
	}
	for i, row := range rows {
		found, ok := d.engine.IndexLookup("demo", "items", "qty", fmt.Sprint(row[1]))
		if !ok || len(found) != 1 || found[0] != i {
			t.Fatalf("index for %v = %v", row, found)
		}
	}
	if len(rows) == 0 {
		if found, _ := d.engine.IndexLookup("demo", "items", "qty", "10"); len(found) != 0 {
			t.Fatal("ghost key", found)
		}
	}
}

// Crash hooks run on actual WAL writes after the SQL transaction was buffered.
func TestReviewCrash(t *testing.T) {
	const key = "VAULTDB_ATOMIC_CHILD_DIR"
	if dir := os.Getenv(key); dir != "" {
		d := openAtomicDB(t, dir)
		for _, q := range []string{"BEGIN", "INSERT INTO items VALUES (1,10)", "INSERT INTO items VALUES (2,20)"} {
			executor.ExecuteSQL(t, d.s, q)
		}
		phase := os.Getenv("VAULTDB_ATOMIC_PHASE")
		n := 0
		d.file.beforeWrite = func() error {
			n++
			if fmt.Sprint(n) == phase {
				os.Exit(73)
			}
			return nil
		}
		d.file.onSync = func() error {
			if phase == "sync" && n == 3 {
				os.Exit(73)
			}
			return nil
		}
		executor.ExecuteSQL(t, d.s, "COMMIT")
		if n != 3 {
			t.Fatalf("expected 2 inserts and 1 commit, got %d WAL records", n)
		}
		if phase == "ack" {
			os.Exit(73)
		}
		t.Fatal("crash hook missed")
	}
	for _, phase := range []string{"1", "2", "3", "sync", "ack"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			d := openAtomicDB(t, dir)
			d.seed(t)
			d.close(t)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReviewCrash$")
			child.Env = append(os.Environ(), key+"="+dir, "VAULTDB_ATOMIC_PHASE="+phase)
			output, err := child.CombinedOutput()
			if child.ProcessState == nil || child.ProcessState.ExitCode() != 73 {
				t.Fatalf("%v %s", err, output)
			}
			want := "[]"
			if phase == "sync" || phase == "ack" {
				want = "[[1 10] [2 20]]"
			}
			for range 2 {
				d = openAtomicDB(t, dir)
				d.verify(t, want)
				d.close(t)
			}
		})
	}
}

func TestAtomicCommitSync(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("explicit=%v/failure=%v", explicit, fail), func(t *testing.T) {
				dir := t.TempDir()
				d := openAtomicDB(t, dir)
				d.seed(t)
				d.close(t)
				d = openAtomicDB(t, dir)
				q := "INSERT INTO items VALUES (1,10)"
				if explicit {
					executor.ExecuteSQL(t, d.s, "BEGIN")
					executor.ExecuteSQL(t, d.s, q)
					q = "COMMIT"
				}
				entered := make(chan struct{})
				release := make(chan struct{})
				d.file.onSync = func() error {
					close(entered)
					select {
					case <-release:
					case <-time.After(5 * time.Second):
						return errors.New("test release timeout")
					}
					if fail {
						return errors.New("injected sync failure")
					}
					return nil
				}
				done := make(chan error, 1)
				go func() { done <- d.run(q) }()
				select {
				case <-entered:
				case err := <-done:
					t.Fatalf("returned before Sync: %v", err)
				case <-time.After(5 * time.Second):
					t.Fatal("Sync hook missed")
				}
				select {
				case err := <-done:
					t.Fatalf("returned during Sync: %v", err)
				default:
				}
				close(release)
				var err error
				select {
				case err = <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("Sync did not return")
				}
				d.file.onSync = nil
				if fail {
					if err == nil || !strings.Contains(err.Error(), "outcome unknown") {
						t.Fatalf("unknown commit: %v", err)
					}
					if err = d.run("INSERT INTO items VALUES (2,20)"); err == nil {
						t.Fatal("write allowed after sync failure")
					}
					if err = d.engine.FinalCheckpoint(); err == nil {
						t.Fatal("checkpoint allowed after sync failure")
					}
				} else if err != nil || d.w.UnsyncedRecords() != 0 {
					t.Fatalf("commit: %v, unsynced: %d", err, d.w.UnsyncedRecords())
				}
				records, err := d.w.Recover()
				if err != nil || len(records) != 2 || records[0].OpType != wal.OpPageInsert || records[1].OpType != wal.OpCommit || records[0].TxID != records[1].TxID {
					t.Fatalf("invalid group %v %v", records, err)
				}
				d.close(t)
				d = openAtomicDB(t, dir)
				defer d.close(t)
				d.verify(t, "[[1 10]]")
			})
		}
	}
}

func TestAtomicMixedWrites(t *testing.T) {
	for _, abort := range []bool{false, true} {
		t.Run(fmt.Sprintf("abort=%v", abort), func(t *testing.T) {
			dir := t.TempDir()
			d := openAtomicDB(t, dir)
			d.seed(t)
			for _, q := range []string{
				"CREATE TABLE item_log (id INT PRIMARY KEY)",
				"INSERT INTO items VALUES (1,10),(2,20)",
				"BEGIN",
				"UPDATE items SET qty=11 WHERE id=1",
				"INSERT INTO item_log VALUES (3)",
				"DELETE FROM items WHERE id=2",
				"INSERT INTO items VALUES (4,40)",
			} {
				executor.ExecuteSQL(t, d.s, q)
			}
			if abort {
				executor.ExecuteSQL(t, d.s, "INSERT INTO item_log VALUES (3)")
			}
			err := d.run("COMMIT")
			if (err != nil) != abort {
				t.Fatalf("commit error: %v", err)
			}
			want, hist := "[[1 11] [4 40]]", "[[3]]"
			if abort {
				want, hist = "[[1 10] [2 20]]", "[]"
			}
			for i := range 3 {
				if i != 0 {
					d = openAtomicDB(t, dir)
				}
				d.verify(t, want)
				if rows, err := d.engine.ReadCurrentRows("demo", "item_log"); err != nil || fmt.Sprint(rows) != hist {
					t.Fatalf("item_log %v, %v want %s", rows, err, hist)
				}
				d.close(t)
			}
		})
	}
}

func TestAtomicAsyncClose(t *testing.T) {
	dir := t.TempDir()
	d := openAtomicDB(t, dir)
	d.seed(t)
	d.s.SetVariable("synchronous_commit", "off")
	executor.ExecuteSQL(t, d.s, "INSERT INTO items VALUES (1,10)")
	if d.w.UnsyncedRecords() == 0 {
		t.Fatal("autocommit unexpectedly synchronous")
	}
	executor.ExecuteSQL(t, d.s, "BEGIN")
	executor.ExecuteSQL(t, d.s, "INSERT INTO items VALUES (2,20)")
	executor.ExecuteSQL(t, d.s, "COMMIT")
	if d.w.UnsyncedRecords() == 0 {
		t.Fatal("explicit commit unexpectedly synchronous")
	}
	d.close(t)
	if d.w.UnsyncedRecords() != 0 {
		t.Fatal("close did not drain pending WAL writes")
	}
	d = openAtomicDB(t, dir)
	defer d.close(t)
	d.verify(t, "[[1 10] [2 20]]")
}

func TestAtomicTriggerFailure(t *testing.T) {
	dir := t.TempDir()
	d := openAtomicDB(t, dir)
	d.seed(t)
	for _, q := range []string{
		"CREATE TABLE audit_events (id INT PRIMARY KEY)",
		"CREATE TRIGGER qty_log AFTER INSERT ON items BEGIN INSERT INTO audit_events VALUES (1); END;",
		"BEGIN",
		"INSERT INTO items VALUES (1,10)",
		"COMMIT",
	} {
		executor.ExecuteSQL(t, d.s, q)
	}
	if rows, err := d.engine.ReadCurrentRows("demo", "audit_events"); err != nil || fmt.Sprint(rows) != "[[1]]" {
		t.Fatalf("trigger rows %v: %v", rows, err)
	}
	if err := d.run("INSERT INTO items VALUES (2,20)"); err == nil {
		t.Fatal("expected trigger error")
	}
	d.verify(t, "[[1 10]]")
	d.close(t)
	d = openAtomicDB(t, dir)
	defer d.close(t)
	d.verify(t, "[[1 10]]")
}

func TestAtomicBeforeDecisionWriteError(t *testing.T) {
	for _, failAt := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(failAt), func(t *testing.T) {
			dir := t.TempDir()
			d := openAtomicDB(t, dir)
			d.seed(t)
			for _, q := range []string{"BEGIN", "INSERT INTO items VALUES (1,10)", "INSERT INTO items VALUES (2,20)"} {
				executor.ExecuteSQL(t, d.s, q)
			}
			n := 0
			fail := errors.New("injected WAL append error")
			d.file.beforeWrite = func() error {
				n++
				if n == failAt {
					return fail
				}
				return nil
			}
			if err := d.run("COMMIT"); !errors.Is(err, fail) || errors.Is(err, wal.ErrCommitUnknown) {
				t.Fatalf("expected definitive failure, got %v", err)
			}
			d.file.beforeWrite = nil
			d.verify(t, "[]")
			executor.ExecuteSQL(t, d.s, "INSERT INTO items VALUES (1,30)")
			d.close(t)
			d = openAtomicDB(t, dir)
			defer d.close(t)
			d.verify(t, "[[1 30]]")
		})
	}
}

func TestAtomicInsertSyncFailureRecovery(t *testing.T) {
	const childDir = "VAULTDB_INSERT_SYNC_FAILURE_DIR"
	wantPayload := strings.Repeat("b", 4500)
	if dir := os.Getenv(childDir); dir != "" {
		d := openAtomicDB(t, dir)
		d.w.SyncBatchSize = 0
		fail := errors.New("injected WAL data sync failure")
		d.file.onSync = func() error {
			d.file.onSync = nil
			return fail
		}
		loser := fmt.Sprintf("INSERT INTO payloads VALUES (1, '%s')", strings.Repeat("a", 4500))
		if err := d.run(loser); !errors.Is(err, fail) || errors.Is(err, wal.ErrCommitUnknown) {
			t.Fatalf("expected a definitive insert failure, got %v", err)
		}
		if err := d.w.Err(); err != nil {
			t.Fatalf("WAL poisoned before a commit decision: %v", err)
		}
		executor.ExecuteSQL(t, d.s, fmt.Sprintf("INSERT INTO payloads VALUES (2, '%s')", wantPayload))
		// With a one-page buffer pool this evicts the payload table's page.
		executor.ExecuteSQL(t, d.s, "INSERT INTO items VALUES (1, 10)")
		os.Exit(73)
	}

	dir := t.TempDir()
	d := openAtomicDB(t, dir)
	d.seed(t)
	executor.ExecuteSQL(t, d.s, "CREATE TABLE payloads (id INT, body TEXT)")
	d.close(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAtomicInsertSyncFailureRecovery$")
	child.Env = append(os.Environ(), childDir+"="+dir)
	output, err := child.CombinedOutput()
	if child.ProcessState == nil || child.ProcessState.ExitCode() != 73 {
		t.Fatalf("child did not reach the crash point: %v\n%s", err, output)
	}

	d = openAtomicDB(t, dir)
	defer d.close(t)
	rows, err := d.engine.ReadCurrentRows("demo", "payloads")
	if err != nil || len(rows) != 1 || fmt.Sprint(rows[0][0]) != "2" || rows[0][1] != wantPayload {
		t.Fatalf("expected only the retried insert after recovery, got %d rows, error %v", len(rows), err)
	}
}

func TestAtomicTruncate(t *testing.T) {
	dir := t.TempDir()
	d := openAtomicDB(t, dir)
	d.seed(t)
	executor.ExecuteSQL(t, d.s, "INSERT INTO items VALUES (1,10)")
	executor.ExecuteSQL(t, d.s, "BEGIN")
	executor.ExecuteSQL(t, d.s, "TRUNCATE TABLE items")
	executor.ExecuteSQL(t, d.s, "ROLLBACK")
	d.verify(t, "[[1 10]]")
	executor.ExecuteSQL(t, d.s, "TRUNCATE TABLE items")
	if d.engine.Journal().UnsyncedRecords() != 0 {
		t.Fatal("returned before WAL sync")
	}
	d.verify(t, "[]")
	executor.ExecuteSQL(t, d.s, "INSERT INTO items VALUES (1,20)")
	d.close(t)
	d = openAtomicDB(t, dir)
	defer d.close(t)
	d.verify(t, "[[1 20]]")
}
