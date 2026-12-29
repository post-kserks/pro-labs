package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestCheckpointSyncFailureRetainsWAL(t *testing.T) {
	const dirEnv = "VAULTDB_CHECKPOINT_SYNC_TEST_DIR"
	const faultEnv = "VAULTDB_CHECKPOINT_SYNC_TEST_FAULT"
	if dir := os.Getenv(dirEnv); dir != "" {
		runCheckpointSyncFailure(t, dir, os.Getenv(faultEnv))
		os.Exit(73) // Skip graceful shutdown so it cannot complete the checkpoint.
	}

	for _, tc := range []struct {
		name, fault   string
		directorySync bool
	}{
		{"second_heap_segment", filepath.Join("demo", "items", "0001.heap"), false},
		{"table_directory", filepath.Join("demo", "items"), true},
		{"database_directory", "demo", true},
		{"data_directory", "..", true},
		{"catalog_cache", "_catalog.bin.tmp", false},
		{"catalog_file", "_catalog.json.tmp", false},
		{"catalog_publication", "publish catalog", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.directorySync && runtime.GOOS == "windows" {
				t.Skip("directory Sync is unavailable on Windows")
			}
			dir := t.TempDir()
			seedCheckpointSyncFailure(t, dir)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCheckpointSyncFailureRetainsWAL$")
			cmd.Env = append(os.Environ(), dirEnv+"="+dir, faultEnv+"="+tc.fault)
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 73 {
				t.Fatalf("checkpoint crash process: %v\n%s", err, out)
			}

			for attempt := 1; attempt <= 2; attempt++ {
				t.Run(fmt.Sprintf("reopen_%d", attempt), func(t *testing.T) {
					e := checkpointDB(t, dir)
					t.Cleanup(func() {
						if err := e.Close(); err != nil {
							t.Error(err)
						}
					})
					assertCheckpointRows(t, e, "items", map[int64]int64{1: 10, 2: 25, 3: 30, 4: 40})
					assertCheckpointRows(t, e, "orders", map[int64]int64{11: 110, 12: 120})
					if positions, _ := e.IndexLookup("demo", "orders", "id", "10"); len(positions) != 0 {
						t.Fatalf("orders recovered a deleted index key: %v", positions)
					}
				})
			}
		})
	}
}

func seedCheckpointSyncFailure(t *testing.T, dir string) {
	t.Helper()
	e := checkpointDB(t, dir)
	if err := e.CreateDatabase("demo"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []struct {
		name string
		rows []Row
	}{
		{"items", []Row{{int64(1), int64(10)}, {int64(2), int64(20)}}},
		{"orders", []Row{{int64(10), int64(100)}, {int64(11), int64(110)}}},
	} {
		schema := TableSchema{Name: table.name, Columns: []ColumnSchema{
			{Name: "id", Type: "INT", PrimaryKey: true},
			{Name: "qty", Type: "INT"},
		}}
		if err := e.CreateTable("demo", schema); err != nil {
			t.Fatal(err)
		}
		if _, err := e.InsertRows("demo", table.name, table.rows); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.doCheckpoint(); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	// An empty trailing segment takes the real segment Sync path without a 1 GiB fixture.
	if err := os.WriteFile(filepath.Join(e.tablePath("demo", "items"), "0001.heap"), nil, 0600); err != nil {
		t.Fatal(err)
	}
}

func runCheckpointSyncFailure(t *testing.T, dir, fault string) {
	t.Helper()
	e := checkpointDB(t, dir)
	if _, err := e.InsertRows("demo", "items", []Row{{int64(3), int64(30)}, {int64(4), int64(40)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.UpdateRows("demo", "items", []int{1}, map[string]Value{"qty": int64(25)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DeleteRows("demo", "orders", []int{0}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.InsertRows("demo", "orders", []Row{{int64(12), int64(120)}}); err != nil {
		t.Fatal(err)
	}
	walPath := filepath.Join(dir, "checkpoint.wal")
	before, err := os.ReadFile(walPath)
	if err != nil || len(before) == 0 {
		t.Fatalf("read pending WAL: size %d, error %v", len(before), err)
	}
	oldCatalog, err := os.ReadFile(e.catalogPath())
	if err != nil {
		t.Fatal(err)
	}

	failure := errors.New("injected Sync failure")
	synced := make(map[string]bool)
	hits := 0
	err = e.checkpointWithSync(nil, func(path string, sync func() error) error {
		step, err := filepath.Rel(e.rootDir, path)
		if err != nil {
			return err
		}
		if step == "." && synced["_catalog.json.tmp"] {
			step = "publish catalog"
		}
		if step == fault {
			hits++
			return failure
		}
		if err := sync(); err != nil {
			return err
		}
		synced[step] = true
		return nil
	})
	if hits != 1 || !errors.Is(err, failure) {
		t.Fatalf("checkpoint stopped with %v, hit %s %d times", err, fault, hits)
	}
	if fault == filepath.Join("demo", "items", "0001.heap") && !synced[filepath.Join("demo", "items", "0000.heap")] {
		t.Fatal("first heap segment was not synced before failing the second")
	}
	after, err := os.ReadFile(walPath)
	if err != nil || !bytes.HasPrefix(after, before) {
		t.Fatalf("checkpoint changed the pending WAL: size %d before, %d after, error %v", len(before), len(after), err)
	}
	catalog, err := os.ReadFile(e.catalogPath())
	if err != nil {
		t.Fatal(err)
	}
	if published := !bytes.Equal(catalog, oldCatalog); published != (fault == "publish catalog") {
		t.Fatalf("unexpected catalog publication at %s: %v", fault, published)
	}
}

func assertCheckpointRows(t *testing.T, e *PageStorageEngine, table string, want map[int64]int64) {
	t.Helper()
	rows, err := e.ReadCurrentRows("demo", table)
	if err != nil || len(rows) != len(want) {
		t.Fatalf("%s rows %v, error %v, want %v", table, rows, err, want)
	}
	count, err := e.CountRows("demo", table)
	if err != nil || count != len(want) {
		t.Fatalf("%s row count %d, error %v, want %d", table, count, err, len(want))
	}
	seen := make(map[int64]bool, len(rows))
	for pos, row := range rows {
		id := row[0].(int64)
		qty, ok := want[id]
		if !ok || seen[id] || row[1] != qty {
			t.Fatalf("unexpected row in %s: %v, want %v", table, row, want)
		}
		seen[id] = true
		positions, ok := e.IndexLookup("demo", table, "id", fmt.Sprint(id))
		if !ok || len(positions) != 1 || positions[0] != pos {
			t.Fatalf("%s index key %d: positions %v, want [%d]", table, id, positions, pos)
		}
	}
}
