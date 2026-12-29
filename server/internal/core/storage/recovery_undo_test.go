package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"vaultdb/internal/core/storage/page"
	"vaultdb/internal/core/wal"
)

// Each tuple takes more than half a page, including its header.
func undoRow(id, qty int64) Row {
	return Row{id, qty, strings.Repeat("x", page.PageSize/2)}
}

func TestRecoveryRestartInsideUndo(t *testing.T) {
	const env = "VAULTDB_UNDO_CRASH_DIR"
	if dir := os.Getenv(env); dir != "" {
		runUndoCrash(t, dir, os.Getenv("VAULTDB_UNDO_STEP"), os.Getenv("VAULTDB_TRUNCATE_FAULT"))
		t.Fatal("missed crash point")
	}

	for _, phase := range []string{"recovery", "checkpoint"} {
		for _, fault := range []string{"none", "before", "after", "seek", "sync"} {
			if phase == "checkpoint" && fault == "none" {
				continue
			}
			t.Run(phase+"/"+fault, func(t *testing.T) {
				dir := t.TempDir()
				seed := seedUndoRows(t, dir)
				crash := func(step string) {
					t.Helper()
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRecoveryRestartInsideUndo$")
					cmd.Env = append(os.Environ(), env+"="+dir, "VAULTDB_UNDO_STEP="+step, "VAULTDB_TRUNCATE_FAULT="+fault)
					out, err := cmd.CombinedOutput()
					if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 74 {
						t.Fatalf("crash at %s: %v\n%s", step, err, out)
					}
				}
				if phase == "recovery" {
					crash("write")
					before := readPendingWAL(t, dir)
					crash("undo")
					if !bytes.Equal(before, readPendingWAL(t, dir)) {
						t.Fatal("interrupted undo changed the original WAL")
					}
				}
				if fault != "none" {
					crash(phase)
				}
				for i := 1; i <= 2; i++ {
					t.Run(fmt.Sprintf("reopen_%d", i), func(t *testing.T) {
						e := checkpointDB(t, dir)
						t.Cleanup(func() {
							if err := e.Close(); err != nil {
								t.Error(err)
							}
						})
						checkUndoRows(t, e, seed, phase == "recovery")
					})
				}
			})
		}
	}
}

func seedUndoRows(t *testing.T, dir string) uint64 {
	t.Helper()
	e := checkpointDB(t, dir)
	if err := e.CreateDatabase("demo"); err != nil {
		t.Fatal(err)
	}
	if err := e.CreateTable("demo", TableSchema{Name: "items", Columns: []ColumnSchema{
		{Name: "id", Type: "INT", PrimaryKey: true},
		{Name: "qty", Type: "INT"},
		{Name: "padding", Type: "TEXT"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := e.CreateIndexUnique("demo", "items", "uq_qty", "qty", "btree"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.InsertRows("demo", "items", []Row{undoRow(1, 10), undoRow(2, 20), undoRow(3, 30)}); err != nil {
		t.Fatal(err)
	}
	seed := e.SnapshotXID()
	if err := e.doCheckpoint(); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	return seed
}

func readPendingWAL(t *testing.T, dir string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "checkpoint.wal"))
	if err != nil || len(data) == 0 {
		t.Fatalf("missing pending WAL: %v", err)
	}
	return data
}

func runUndoCrash(t *testing.T, dir, step, fault string) {
	path := filepath.Join(dir, "checkpoint.wal")
	f, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	file := &truncateFaultFile{File: f, failure: errors.New("injected WAL truncation failure")}
	w, err := wal.OpenFile(path, file)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewPageStorageEngine(dir, w, newTestTxManager())
	if err != nil {
		t.Fatal(err)
	}
	if step == "undo" {
		err := e.recoverFromWAL(nil, func() {
			checkPartialUndo(t, e)
			os.Exit(74)
		})
		t.Fatalf("undo barrier not reached: %v", err)
	}
	if step != "recovery" {
		if err := e.RecoverFromWAL(); err != nil {
			t.Fatal(err)
		}
		if n, err := e.UpdateRows("demo", "items", []int{0}, map[string]Value{"qty": int64(11)}); err != nil || n != 1 {
			t.Fatalf("update: %d %v", n, err)
		}
	}
	if step == "write" {
		err := AtomicWrite(e, 0, false, nil, func(s StorageEngine) error {
			if err := s.TruncateTable("demo", "items"); err != nil {
				return err
			}
			if _, err := s.InsertRows("demo", "items", []Row{undoRow(4, 40)}); err != nil {
				return err
			}
			if _, err := w.Flush(); err != nil {
				return err
			}
			os.Exit(74) // no decision, no heap flush
			return nil
		})
		t.Fatalf("writer did not reach crash point: %v", err)
	}
	before := readPendingWAL(t, dir)
	file.fault = fault
	if step == "checkpoint" {
		err = e.doCheckpoint()
	} else {
		err = e.RecoverFromWAL()
	}
	if !errors.Is(err, file.failure) {
		t.Fatalf("expected truncation failure, got %v", err)
	}
	file.fault = "" // the I/O fault has cleared, but the file state is still uncertain
	if err := CheckHealthy(e); !errors.Is(err, file.failure) {
		t.Fatalf("engine lost truncation error: %v", err)
	}
	if _, err := w.AppendCommitSync(99, nil); !errors.Is(err, file.failure) {
		t.Fatalf("unexpected append after failed truncation: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || (fault == "before" && !bytes.HasPrefix(after, before)) || (fault != "before" && len(after) != 0) {
		t.Fatalf("unexpected WAL after %s: before %d, after %d, error %v", fault, len(before), len(after), err)
	}
	os.Exit(74) // avoid a graceful close that could sync the file again
}

func checkPartialUndo(t *testing.T, e *PageStorageEngine) {
	t.Helper()
	tab := e.tables["demo/items"]
	if err := tab.heap.Sync(); err != nil {
		t.Fatal(err)
	}
	// Inspect the persisted intermediate state: exactly one of three
	// deletions was undone, and the final insert is still live.
	loser := e.catalog.CurrentTxID + 2
	for i, want := range []uint64{loser - 1, 0, loser, loser, 0} {
		var pg page.Page
		if err := tab.heap.ReadPage(pageIDAt(tab.tableID, uint32(i)), &pg); err != nil {
			t.Fatal(err)
		}
		raw := pg.GetTuple(0)
		if len(raw) < 16 || binary.LittleEndian.Uint64(raw[8:])&TxIDMask != want {
			t.Fatalf("page %d: expected one tuple with xmax %d", i, want)
		}
	}
}

type truncateFaultFile struct {
	*os.File
	fault     string
	failure   error
	shortened bool
}

func (f *truncateFaultFile) Truncate(n int64) error {
	if f.fault == "before" {
		return f.failure
	}
	if err := f.File.Truncate(n); err != nil {
		return err
	}
	f.shortened = f.fault != ""
	if f.fault == "after" {
		return f.failure
	}
	return nil
}

func (f *truncateFaultFile) Seek(offset int64, whence int) (int64, error) {
	if f.shortened && f.fault == "seek" {
		return 0, f.failure
	}
	return f.File.Seek(offset, whence)
}

func (f *truncateFaultFile) Sync() error {
	if f.shortened && f.fault == "sync" {
		return f.failure
	}
	return f.File.Sync()
}

func checkUndoRows(t *testing.T, e *PageStorageEngine, seed uint64, interrupted bool) {
	t.Helper()
	first, second, third, updated := undoRow(1, 10), undoRow(2, 20), undoRow(3, 30), undoRow(1, 11)
	want := []VersionedRow{{seed, seed + 1, first}, {seed, 0, second}, {seed, 0, third}, {seed + 1, 0, updated}}
	if interrupted {
		// The slot stays reserved. Its version is invisible at every boundary.
		want = append(want, VersionedRow{seed + 2, seed + 2, undoRow(4, 40)})
	}
	history, err := e.AllRowHistory("demo", "items")
	if err != nil || len(history) != len(want) {
		t.Fatalf("unexpected history: %d versions, want %d, error %v", len(history), len(want), err)
	}
	for i, v := range history {
		if !reflect.DeepEqual(v, want[i]) {
			t.Fatalf("version %d has xmin/xmax %d/%d, want %d/%d, row matches: %t", i,
				v.CreatedTx, v.DeletedTx, want[i].CreatedTx, want[i].DeletedTx, reflect.DeepEqual(v.Data, want[i].Data))
		}
	}
	for boundary, rows := range map[uint64][]Row{
		seed:     {first, second, third},
		seed + 1: {second, third, updated},
		seed + 2: {second, third, updated},
	} {
		got, err := e.ReadRowsAsOf("demo", "items", boundary)
		if err != nil || !reflect.DeepEqual(got, rows) {
			t.Fatalf("unexpected snapshot at %d: %d rows, error %v", boundary, len(got), err)
		}
	}
	assertCheckpointRows(t, e, "items", map[int64]int64{2: 20, 3: 30, 1: 11})
	for pos, key := range []string{"20", "30", "11"} {
		got, ok := e.IndexLookup("demo", "items", "qty", key)
		if !ok || !reflect.DeepEqual(got, []int{pos}) {
			t.Fatalf("qty %s: positions %v, want [%d]", key, got, pos)
		}
	}
	for _, key := range [][2]string{{"id", "4"}, {"qty", "40"}, {"qty", "10"}} {
		if got, ok := e.IndexLookup("demo", "items", key[0], key[1]); ok || len(got) != 0 {
			t.Fatalf("stale key %v: %v", key, got)
		}
	}
}
