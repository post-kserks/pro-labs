package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vaultdb/internal/core/wal"
)

func openBeforeReplay(t *testing.T, dir string) *PageStorageEngine {
	t.Helper()
	w, err := wal.Open(filepath.Join(dir, "checkpoint.wal"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewPageStorageEngine(dir, w, newTestTxManager())
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// Append physical records without updating the heap. This models pages still
// in the old process's write-back cache at the moment it exited.
func logRecoveryRow(t *testing.T, w *wal.WAL, db, table string, xid uint64, slot uint16, id int64, commit bool) {
	t.Helper()
	data, err := encodePageTuple(xid, 0, Row{id, id * 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.AppendWithTx(xid, wal.OpPageInsert, wal.WALPageInsertPayload{DB: db, Table: table, SlotNo: slot, XID: xid, TupleData: data}); err != nil {
		t.Fatal(err)
	}
	if commit {
		if _, err = w.AppendCommitSync(xid, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func checkRecoveredRow(t *testing.T, e *PageStorageEngine, db, table string, id int64) {
	t.Helper()
	rows, err := e.ReadCurrentRows(db, table)
	if err != nil || fmt.Sprint(rows) != fmt.Sprintf("[[%d %d]]", id, id*10) {
		t.Fatalf("%s.%s rows %v: %v", db, table, rows, err)
	}
	if got, ok := e.IndexLookup(db, table, "qty", fmt.Sprint(id*10)); !ok || fmt.Sprint(got) != "[0]" {
		t.Fatalf("%s.%s index %v, found %t", db, table, got, ok)
	}
	if got := e.catalog.RowCounts[db+"/"+table]; got != 1 {
		t.Fatalf("%s count = %d", table, got)
	}
}

func TestRecoveryRestartAfterLegacyTruncate(t *testing.T) {
	const env = "VAULTDB_REDO_CRASH_DIR"
	if dir := os.Getenv(env); dir != "" {
		e := openBeforeReplay(t, dir)
		err := e.recoverFromWAL(func() {
			// Make the intermediate state deterministic even on a write-back heap.
			for _, table := range []string{"items", "other"} {
				tab := e.tables["demo/"+table]
				if tab == nil {
					t.Fatalf("missing %s at redo barrier", table)
				}
				if err := tab.heap.Sync(); err != nil {
					t.Fatal(err)
				}
			}
			os.Exit(72)
		}, nil)
		t.Fatalf("did not reach redo barrier: %v", err)
	}
	for _, gap := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing_segment_%t", gap), func(t *testing.T) {
			dir := t.TempDir()
			e := checkpointDB(t, dir)
			seedCheckpoint(t, e)
			if err := e.CreateTable("demo", TableSchema{Name: "other", Columns: []ColumnSchema{{Name: "id", Type: "INT"}, {Name: "qty", Type: "INT"}}}); err != nil {
				t.Fatal(err)
			}
			for _, table := range []string{"items", "other"} {
				if err := e.CreateIndexUnique("demo", table, table+"_qty", "qty", "btree"); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.doCheckpoint(); err != nil {
				t.Fatal(err)
			}
			// The old loser refers to a slot reused by a different transaction.
			// XIDs intentionally do not increase across the legacy truncate.
			logRecoveryRow(t, e.wal, "demo", "items", 98, 1, 11, false)
			logRecoveryRow(t, e.wal, "demo", "other", 55, 0, 5, true)
			if _, err := e.wal.AppendWithTx(4, wal.OpTruncateTable, wal.WALTruncateTablePayload{DB: "demo", Table: "items"}); err != nil {
				t.Fatal(err)
			}
			logRecoveryRow(t, e.wal, "demo", "items", 56, 0, 6, true)
			logRecoveryRow(t, e.wal, "demo", "items", 57, 1, 7, false)
			logRecoveryRow(t, e.wal, "demo", "other", 58, 1, 8, false)
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
			if gap {
				// A previous replay died after unlinking the original heap, before CreateHeapFile.
				if err := os.Remove(filepath.Join(e.tablePath("demo", "items"), "0000.heap")); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRecoveryRestartAfterLegacyTruncate$")
			cmd.Env = append(os.Environ(), env+"="+dir)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 72 {
				t.Fatalf("child: %v, %s", err, out)
			}
			for i := 0; i < 2; i++ {
				e = checkpointDB(t, dir)
				checkRecoveredRow(t, e, "demo", "items", 6)
				checkRecoveredRow(t, e, "demo", "other", 5)
				if err := e.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestRecoveryRetainsWALOnInvalidMetadata(t *testing.T) {
	for _, tc := range []struct{ name, file, broken, reason string }{
		{"schema", "_schema.json", "{", "demo/items"},
		{"index", ".indexes.json", `[{"name":"uq_qty","column":"missing","type":"btree","unique":true}]`, "uq_qty"},
		{"index_type", ".indexes.json", `[{"name":"uq_qty","column":"qty","type":"unknown","unique":true}]`, "uq_qty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			e := checkpointDB(t, dir)
			seedCheckpoint(t, e)
			if err := e.CreateIndexUnique("demo", "items", "uq_qty", "qty", "btree"); err != nil {
				t.Fatal(err)
			}
			if err := e.doCheckpoint(); err != nil {
				t.Fatal(err)
			}
			logRecoveryRow(t, e.wal, "demo", "items", 67, 1, 2, true)
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(e.tablePath("demo", "items"), tc.file)
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(path, []byte(tc.broken), 0600); err != nil {
				t.Fatal(err)
			}
			walPath := filepath.Join(dir, "checkpoint.wal")
			before, err := os.ReadFile(walPath)
			if err != nil || len(before) == 0 {
				t.Fatal("missing WAL", err)
			}
			e = openBeforeReplay(t, dir)
			err = e.RecoverFromWAL()
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("want failure naming %q, got %v", tc.reason, err)
			}
			if err = e.Close(); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(walPath)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("recovery changed WAL: %v", err)
			}
			if err = os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				e = checkpointDB(t, dir)
				rows, err := e.ReadCurrentRows("demo", "items")
				if err != nil || fmt.Sprint(rows) != "[[1 10] [2 20]]" {
					t.Fatalf("rows %v: %v", rows, err)
				}
				if got, ok := e.IndexLookup("demo", "items", "qty", "20"); !ok || fmt.Sprint(got) != "[1]" {
					t.Fatalf("index positions: %v", got)
				}
				if err = e.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestRecoveryUnderscoreDatabase(t *testing.T) {
	dir := t.TempDir()
	e := checkpointDB(t, dir)
	if err := e.CreateDatabase("_local"); err != nil {
		t.Fatal(err)
	}
	if err := e.CreateTable("_local", TableSchema{Name: "items", Columns: []ColumnSchema{{Name: "id", Type: "INT"}, {Name: "qty", Type: "INT"}}}); err != nil {
		t.Fatal(err)
	}
	if err := e.CreateIndexUnique("_local", "items", "uq_qty", "qty", "btree"); err != nil {
		t.Fatal(err)
	}
	if err := e.doCheckpoint(); err != nil {
		t.Fatal(err)
	}
	logRecoveryRow(t, e.wal, "_local", "items", 55, 0, 9, true)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		e = checkpointDB(t, dir)
		checkRecoveredRow(t, e, "_local", "items", 9)
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRecoveryRetainsWALOnSegmentGap(t *testing.T) {
	dir := t.TempDir()
	e := checkpointDB(t, dir)
	seedCheckpoint(t, e)
	if err := e.doCheckpoint(); err != nil {
		t.Fatal(err)
	}
	logRecoveryRow(t, e.wal, "demo", "items", 67, 1, 2, true)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	// A later segment is still present, so the gap cannot be end-of-table.
	if err := os.WriteFile(filepath.Join(e.tablePath("demo", "items"), "0002.heap"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	e = openBeforeReplay(t, dir)
	defer e.Close()
	if err := e.RecoverFromWAL(); err == nil || !strings.Contains(err.Error(), "0001.heap") {
		t.Fatalf("want missing segment, got %v", err)
	}
	entries, err := e.wal.Recover()
	if err != nil || len(entries) != 2 || entries[1].OpType != wal.OpCommit {
		t.Fatalf("expected insert and commit to survive: %v, %v", entries, err)
	}
}

func TestUnreadableCatalogIsNotAnEmptyDatabase(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pagedb", "_catalog.json"), 0700); err != nil {
		t.Fatal(err)
	}
	e, err := NewPageStorageEngine(dir, nil, newTestTxManager())
	if err == nil {
		e.Close()
		t.Fatal("opened database with an unreadable catalog")
	}
	if !strings.Contains(err.Error(), "_catalog.json") {
		t.Fatal(err)
	}
}
