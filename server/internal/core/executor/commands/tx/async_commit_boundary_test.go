package tx_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"vaultdb/internal/core/executor"
	"vaultdb/internal/core/wal"
)

const (
	w4ChildDir      = "VAULTDB_W4_CHILD_DIR"
	w4ChildPhase    = "VAULTDB_W4_CHILD_PHASE"
	w4ChildExplicit = "VAULTDB_W4_CHILD_EXPLICIT"
	w4ExitCode      = 79
)

func prepareAsyncSQL(t *testing.T, d *atomicDB, explicit bool, insert string) string {
	t.Helper()
	executor.ExecuteSQL(t, d.s, "SET synchronous_commit = 'off'")
	if explicit {
		executor.ExecuteSQL(t, d.s, "BEGIN")
		executor.ExecuteSQL(t, d.s, insert)
		return "COMMIT"
	}
	return insert
}

func requireAsyncWALOrder(t *testing.T, journal *wal.WAL, groups ...[]byte) {
	t.Helper()
	entries, err := journal.Recover()
	if err != nil {
		t.Fatal(err)
	}
	var previousXID uint64
	for _, group := range groups {
		if len(entries) < len(group) {
			t.Fatalf("missing WAL entries: got %d, want group of %d", len(entries), len(group))
		}
		xid := entries[0].TxID
		if xid <= previousXID {
			t.Fatalf("WAL order: XID %d follows %d", xid, previousXID)
		}
		for i, operation := range group {
			entry := entries[i]
			if entry.TxID != xid || entry.OpType != operation {
				t.Fatalf("WAL record %d: operation=%d XID=%d, want operation=%d XID=%d", i, entry.OpType, entry.TxID, operation, xid)
			}
		}
		previousXID = xid
		entries = entries[len(group):]
	}
	if len(entries) != 0 {
		t.Fatalf("extra WAL records: %+v", entries)
	}
}

func requireAsyncReopenTwice(t *testing.T, dir, want string) {
	t.Helper()
	for range 2 {
		d := openAtomicDB(t, dir)
		d.verify(t, want)
		d.close(t)
	}
}

func runAsyncCrashChild(t *testing.T, dir, phase string, explicit bool) {
	t.Helper()
	d := openAtomicDB(t, dir)
	executor.ExecuteSQL(t, d.s, "INSERT INTO items VALUES (1,10)")
	if _, err := d.w.Flush(); err != nil {
		t.Fatal(err)
	}

	var durableEnd int64
	captureEnd := func() error {
		info, err := d.file.Stat()
		if err != nil {
			return err
		}
		durableEnd = info.Size()
		return nil
	}
	if err := captureEnd(); err != nil {
		t.Fatal(err)
	}
	finish := func() {
		if err := os.WriteFile(filepath.Join(dir, "w4-durable-end"), []byte(strconv.FormatInt(durableEnd, 10)), 0o600); err != nil {
			t.Fatal(err)
		}
		// Simulate process exit without storage, session, or WAL Close.
		os.Exit(w4ExitCode)
	}

	q := prepareAsyncSQL(t, d, explicit, "INSERT INTO items VALUES (2,20),(3,30)")
	if phase == "before-decision" {
		writes := 0
		d.file.beforeWrite = func() error {
			writes++
			if writes == 3 {
				finish()
			}
			return nil
		}
	}
	wantUnsynced := uint64(3)
	if phase == "lose-decision" {
		// The two data records fill a batch. Only the decision remains unsynced.
		d.w.SyncBatchSize = 2
		d.file.onSync = captureEnd
		wantUnsynced = 1
	}
	executor.ExecuteSQL(t, d.s, q)
	if phase == "before-decision" {
		t.Fatal("pre-decision crash hook missed")
	}
	if got := d.w.UnsyncedRecords(); got != wantUnsynced {
		t.Fatalf("unsynced WAL records at ACK: got %d, want %d", got, wantUnsynced)
	}
	if phase == "later-sync" {
		executor.ExecuteSQL(t, d.s, "SET synchronous_commit = 'on'")
		executor.ExecuteSQL(t, d.s, "INSERT INTO items VALUES (4,40)")
		if got := d.w.UnsyncedRecords(); got != 0 {
			t.Fatalf("later synchronous COMMIT left %d records pending", got)
		}
	}
	finish()
}

func TestAtomicAsyncCrashBoundary(t *testing.T) {
	if dir := os.Getenv(w4ChildDir); dir != "" {
		runAsyncCrashChild(t, dir, os.Getenv(w4ChildPhase), os.Getenv(w4ChildExplicit) == "true")
		return
	}

	stableGroup := []byte{wal.OpPageInsert, wal.OpCommit}
	for _, explicit := range []bool{false, true} {
		for _, phase := range []string{"before-decision", "after-ack", "lose-tail", "lose-decision", "later-sync"} {
			t.Run(fmt.Sprintf("explicit=%t/%s", explicit, phase), func(t *testing.T) {
				dir := t.TempDir()
				d := openAtomicDB(t, dir)
				d.seed(t)
				d.close(t)

				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAtomicAsyncCrashBoundary$")
				child.Env = append(os.Environ(), w4ChildDir+"="+dir, w4ChildPhase+"="+phase, w4ChildExplicit+"="+strconv.FormatBool(explicit))
				if output, err := child.CombinedOutput(); child.ProcessState == nil || child.ProcessState.ExitCode() != w4ExitCode {
					t.Fatalf("child missed crash point: %v\n%s", err, output)
				}

				pendingGroup := []byte{wal.OpPageInsert, wal.OpPageInsert}
				if phase != "before-decision" {
					pendingGroup = append(pendingGroup, wal.OpCommit)
				}
				groups := [][]byte{stableGroup, pendingGroup}
				want := "[[1 10] [2 20] [3 30]]"
				switch phase {
				case "before-decision", "lose-tail", "lose-decision":
					want = "[[1 10]]"
				case "later-sync":
					groups = append(groups, stableGroup)
					want = "[[1 10] [2 20] [3 30] [4 40]]"
				}

				walPath := filepath.Join(dir, "db.wal")
				raw, err := os.ReadFile(walPath)
				if err != nil {
					t.Fatal(err)
				}
				// Inspect a copy so WAL.Close syncs only the copy, leaving the
				// crashed process's data directory untouched until recovery.
				inspectionPath := filepath.Join(t.TempDir(), "w4-inspection.wal")
				if err := os.WriteFile(inspectionPath, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				inspect, err := wal.Open(inspectionPath)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := inspect.Close(); err != nil {
						t.Error(err)
					}
				})
				requireAsyncWALOrder(t, inspect, groups...)

				if phase == "lose-tail" || phase == "lose-decision" {
					endText, err := os.ReadFile(filepath.Join(dir, "w4-durable-end"))
					if err != nil {
						t.Fatal(err)
					}
					end, err := strconv.ParseInt(string(endText), 10, 64)
					if err != nil || end <= 0 || end >= int64(len(raw)) {
						t.Fatalf("durable prefix = %q, WAL size = %d, err = %v", endText, len(raw), err)
					}
					// A separate storage fault model drops the unsynced suffix.
					// The ordinary process-exit cases use the unmodified WAL.
					if err := os.Truncate(walPath, end); err != nil {
						t.Fatal(err)
					}
				}
				requireAsyncReopenTwice(t, dir, want)
			})
		}
	}
}

func TestAtomicAsyncBatchSync(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("explicit=%t/fail=%t", explicit, fail), func(t *testing.T) {
				dir := t.TempDir()
				d := openAtomicDB(t, dir)
				d.seed(t)
				d.close(t)
				d = openAtomicDB(t, dir)
				d.w.SyncBatchSize = 4
				q := prepareAsyncSQL(t, d, explicit, "INSERT INTO items VALUES (1,10)")
				executor.ExecuteSQL(t, d.s, q)
				if got := d.w.UnsyncedRecords(); got != 2 {
					t.Fatalf("first ACK left %d unsynced records, want 2", got)
				}

				injected := errors.New("injected batch Sync failure")
				syncs := 0
				d.file.onSync = func() error {
					syncs++
					if fail {
						return injected
					}
					return nil
				}
				q = prepareAsyncSQL(t, d, explicit, "INSERT INTO items VALUES (2,20)")
				err := d.run(q)
				d.file.onSync = nil
				if syncs != 1 {
					t.Fatalf("second COMMIT attempted %d Sync calls, want 1", syncs)
				}
				if fail {
					if !errors.Is(err, injected) || !errors.Is(err, wal.ErrCommitUnknown) {
						t.Fatalf("second COMMIT error = %v, want unknown outcome and injected failure", err)
					}
					if got := d.w.UnsyncedRecords(); got != 4 {
						t.Fatalf("after failed batch Sync have %d pending records, want 4", got)
					}
					if err := d.run("INSERT INTO items VALUES (3,30)"); !errors.Is(err, injected) {
						t.Fatalf("write following failed batch Sync = %v, want failure", err)
					}
				} else if err != nil || d.w.UnsyncedRecords() != 0 {
					t.Fatalf("second COMMIT: %v, unsynced: %d", err, d.w.UnsyncedRecords())
				}
				if explicit && d.run("COMMIT") == nil {
					t.Fatal("COMMIT incorrectly succeeded again on the finished transaction")
				}
				group := []byte{wal.OpPageInsert, wal.OpCommit}
				requireAsyncWALOrder(t, d.w, group, group)
				d.close(t)
				if got := d.w.UnsyncedRecords(); got != 0 {
					t.Fatalf("Close left %d unsynced records", got)
				}
				requireAsyncReopenTwice(t, dir, "[[1 10] [2 20]]")
			})
		}
	}
}

func TestAtomicAsyncCloseSyncFailure(t *testing.T) {
	dir := t.TempDir()
	d := openAtomicDB(t, dir)
	d.seed(t)
	d.close(t)
	d = openAtomicDB(t, dir)
	q := prepareAsyncSQL(t, d, false, "INSERT INTO items VALUES (1,10)")
	executor.ExecuteSQL(t, d.s, q)
	group := []byte{wal.OpPageInsert, wal.OpCommit}
	requireAsyncWALOrder(t, d.w, group)

	injected := errors.New("injected final Sync failure")
	d.file.onSync = func() error { return injected }
	d.s.Close()
	if err := d.engine.Close(); !errors.Is(err, injected) {
		t.Fatalf("Close error = %v, want injected failure", err)
	}
	if got := d.w.UnsyncedRecords(); got != 2 {
		t.Fatalf("failed Close changed pending records to %d, want 2", got)
	}
	// The process can still read bytes which remain in the OS cache.
	requireAsyncReopenTwice(t, dir, "[[1 10]]")
}
