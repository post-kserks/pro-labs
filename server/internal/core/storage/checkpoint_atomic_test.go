package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"vaultdb/internal/core/wal"
)

func checkpointDB(t *testing.T, dir string) *PageStorageEngine {
	t.Helper()
	w, err := wal.Open(filepath.Join(dir, "checkpoint.wal"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewPageStorageEngine(dir, w, newTestTxManager())
	if err != nil {
		t.Fatal(err)
	}
	if err = e.RecoverFromWAL(); err != nil {
		t.Fatal(err)
	}
	return e
}

func seedCheckpoint(t *testing.T, e *PageStorageEngine) {
	t.Helper()
	if err := e.CreateDatabase("demo"); err != nil {
		t.Fatal(err)
	}
	if err := e.CreateTable("demo", TableSchema{Name: "items", Columns: []ColumnSchema{{Name: "id", Type: "INT"}, {Name: "qty", Type: "INT"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.InsertRows("demo", "items", []Row{{int64(1), int64(10)}}); err != nil {
		t.Fatal(err)
	}
}

// The second write is submitted exactly between flushing pages and retiring
// the log. It must either be in the checkpoint or retained in the next WAL.
func TestCheckpointWriterCrash(t *testing.T) {
	const key = "VAULTDB_CHECKPOINT_TEST_DIR"
	if dir := os.Getenv(key); dir != "" {
		e := checkpointDB(t, dir)
		seedCheckpoint(t, e)
		started := make(chan struct{})
		done := make(chan error, 1)
		err := e.checkpoint(func() {
			if e.checkpointMu.TryRLock() {
				e.checkpointMu.RUnlock()
				t.Fatal("writer barrier not held")
			}
			go func() {
				close(started)
				var err error
				switch os.Getenv("VAULTDB_CHECKPOINT_OP") {
				case "update":
					_, err = e.UpdateRows("demo", "items", []int{0}, map[string]Value{"qty": int64(21)})
				case "delete":
					_, err = e.DeleteRows("demo", "items", []int{0})
				case "insert":
					_, err = e.InsertRows("demo", "items", []Row{{int64(2), int64(20)}})
				default:
					err = fmt.Errorf("unknown checkpoint operation")
				}
				done <- err
			}()
			<-started
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = <-done; err != nil {
			t.Fatal(err)
		}
		os.Exit(73)
	}
	for _, tc := range []struct{ op, want string }{
		{"insert", "[[1 10] [2 20]]"},
		{"update", "[[1 21]]"},
		{"delete", "[]"},
	} {
		t.Run(tc.op, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCheckpointWriterCrash$")
			cmd.Env = append(os.Environ(), key+"="+dir, "VAULTDB_CHECKPOINT_OP="+tc.op)
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 73 {
				t.Fatalf("crash hook missed: %v %s", err, out)
			}
			for range 2 {
				e := checkpointDB(t, dir)
				rows, err := e.ReadCurrentRows("demo", "items")
				if err != nil || fmt.Sprint(rows) != tc.want {
					t.Fatalf("recovered %v, %v", rows, err)
				}
				if err := e.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestCheckpointCatalogFailureRetainsWAL(t *testing.T) {
	dir := t.TempDir()
	e := checkpointDB(t, dir)
	defer e.Close()
	seedCheckpoint(t, e)
	// A directory in place of the temp file causes a deterministic failure,
	// including on systems where the test user can override file permissions.
	if err := os.Mkdir(e.catalogPath()+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	if err := e.doCheckpoint(); err == nil {
		t.Fatal("expected catalog error")
	}
	records, err := e.wal.Recover()
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.OpType == wal.OpPageInsert {
			return
		}
	}
	t.Fatal("failed checkpoint discarded insert WAL")
}

func TestCheckpointAfterHeapReplacement(t *testing.T) {
	for _, op := range []string{"vacuum", "alter"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			e := checkpointDB(t, dir)
			seedCheckpoint(t, e)
			if err := e.CreateIndexUnique("demo", "items", "qty_unique", "qty", "btree"); err != nil {
				t.Fatal(err)
			}
			var err error
			if op == "vacuum" {
				_, err = e.Vacuum("demo", "items")
			} else {
				err = e.AlterTableAddColumn("demo", "items", ColumnSchema{Name: "extra", Type: "INT"}, int64(42))
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = e.doCheckpoint(); err != nil {
				t.Fatal(err)
			}
			if err = e.Close(); err != nil {
				t.Fatal(err)
			}
			e = checkpointDB(t, dir)
			defer e.Close()
			rows, err := e.ReadCurrentRows("demo", "items")
			if err != nil || len(rows) != 1 || fmt.Sprint(rows[0][:2]) != "[1 10]" {
				t.Fatalf("rows %v, %v", rows, err)
			}
			if op == "alter" && fmt.Sprint(rows) != "[[1 10 42]]" {
				t.Fatalf("new schema not preserved: %v", rows)
			}
			if idx, ok := e.GetIndex("demo", "items", "qty_unique"); !ok || !idx.IsUnique() {
				t.Error("unique index lost after replacement")
			}
		})
	}
}

func TestRecoveryBetweenHeapRenames(t *testing.T) {
	dir := t.TempDir()
	e := checkpointDB(t, dir)
	seedCheckpoint(t, e)
	if err := e.doCheckpoint(); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	live := e.tablePath("demo", "items")
	if err := os.Rename(live, live+previousHeap); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(live+".vacuum", 0700); err != nil {
		t.Fatal(err)
	}
	e = checkpointDB(t, dir)
	defer e.Close()
	rows, err := e.ReadCurrentRows("demo", "items")
	if err != nil || fmt.Sprint(rows) != "[[1 10]]" {
		t.Fatalf("missing original heap: %v, %v", rows, err)
	}
}

func TestDropColumnRebindsUniqueIndexes(t *testing.T) {
	dir := t.TempDir()
	e := checkpointDB(t, dir)
	seedCheckpoint(t, e)
	if err := e.CreateIndexUnique("demo", "items", "qty_unique", "qty", "btree"); err != nil {
		t.Fatal(err)
	}
	if err := e.CreateIndexMultiUnique("demo", "items", "both", []string{"qty", "id"}); err != nil {
		t.Fatal(err)
	}
	if err := e.AlterTableDropColumn("demo", "items", "id"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		idx, ok := e.GetIndex("demo", "items", "qty_unique")
		if !ok || idx.ColIndex() != 0 || !idx.IsUnique() {
			t.Fatal("remaining UNIQUE index has stale column")
		}
		if _, ok := e.GetIndex("demo", "items", "both"); ok {
			t.Fatal("composite index still references id")
		}
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			e = checkpointDB(t, dir)
		}
	}
}

// Older engines physically discarded segments. Undo must not access the
// previous generation even if the old XID exceeds the truncate record ID.
func TestLegacyTruncateRecovery(t *testing.T) {
	dir := t.TempDir()
	e := checkpointDB(t, dir)
	seedCheckpoint(t, e)
	abort := fmt.Errorf("abort after physical insert")
	err := AtomicWrite(e, 0, false, nil, func(store StorageEngine) error {
		if _, err := store.InsertRows("demo", "items", []Row{{int64(2), int64(20)}}); err != nil {
			return err
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatal(err)
	}
	if _, err := e.wal.AppendWithTx(1, wal.OpTruncateTable, wal.WALTruncateTablePayload{DB: "demo", Table: "items"}); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		e = checkpointDB(t, dir)
		rows, err := e.ReadCurrentRows("demo", "items")
		if err != nil || len(rows) != 0 {
			t.Fatalf("reopen %d: %v, %v", i, rows, err)
		}
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHeapNameReuseRecovery(t *testing.T) {
	for _, op := range []string{"drop", "drop-db", "rename"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			e := checkpointDB(t, dir)
			seedCheckpoint(t, e)
			if err := e.CreateIndexUnique("demo", "items", "qty_unique", "qty", "btree"); err != nil {
				t.Fatal(err)
			}
			var err error
			switch op {
			case "drop":
				err = e.DropTable("demo", "items")
			case "drop-db":
				if err = e.DropDatabase("demo"); err == nil {
					err = e.CreateDatabase("demo")
				}
			case "rename":
				err = e.AlterTableRenameTable("demo", "items", "archived")
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := e.CreateTable("demo", TableSchema{Name: "items", Columns: []ColumnSchema{{Name: "v", Type: "TEXT"}}}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.InsertRows("demo", "items", []Row{{"fresh"}}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if _, ok := e.GetIndex("demo", "items", "qty_unique"); ok {
					t.Fatal("stale index")
				}
				rows, err := e.ReadCurrentRows("demo", "items")
				if err != nil || fmt.Sprint(rows) != "[[fresh]]" {
					t.Fatalf("new table: %v %v", rows, err)
				}
				if op == "rename" {
					rows, err = e.ReadCurrentRows("demo", "archived")
					if err != nil || fmt.Sprint(rows) != "[[1 10]]" {
						t.Fatalf("renamed table: %v %v", rows, err)
					}
					if _, ok := e.GetIndex("demo", "archived", "qty_unique"); !ok {
						t.Fatal("missing renamed index")
					}
				}
				if err := e.Close(); err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					e = checkpointDB(t, dir)
				}
			}
		})
	}
}
