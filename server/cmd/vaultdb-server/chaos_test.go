//go:build chaos

package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
	"vaultdb/internal/core/wal"
)

func TestChaosCrashRecovery(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") == "1" {
		runCrashHelperProcess()
		return
	}

	dataDir := t.TempDir()
	commPath := filepath.Join(dataDir, "committed_ids.txt")

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestChaosCrashRecovery$")
	cmd.Env = append(os.Environ(),
		"GO_WANT_HELPER_PROCESS=1",
		"CHAOS_DATA_DIR="+dataDir,
		"CHAOS_COMM_PATH="+commPath,
		"VAULTDB_AUTH_ENABLED=false",
	)

	// Keep the helper parked on a real pipe until the parent's kill.
	hold, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	ready, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Both workers have reached their durability barrier. A slow machine
	// cannot turn the undo assertion into a test with no pending writes.
	scanner := bufio.NewScanner(ready)
	for scanner.Scan() && scanner.Text() != "writes-ready" {
	}
	if scanner.Text() != "writes-ready" {
		cancel()
		t.Fatalf("child did not finish both write sets: %v, %v", scanner.Err(), cmd.Wait())
	}

	// Forcefully kill child process (SIGKILL / kill -9)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("Failed to kill child process: %v", err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != -1 {
		t.Fatalf("expected forced termination, state=%v, err=%v", cmd.ProcessState, err)
	}

	// Read committed transaction IDs logged by child process
	committedIDs := make(map[int64]bool)
	commFile, err := os.Open(commPath)
	if err != nil {
		t.Fatal(err)
	}
	defer commFile.Close()
	ids := bufio.NewScanner(commFile)
	for ids.Scan() {
		id, err := strconv.ParseInt(strings.TrimSpace(ids.Text()), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		committedIDs[id] = true
	}
	if err := ids.Err(); err != nil {
		t.Fatal(err)
	}
	if len(committedIDs) != chaosCommits {
		t.Fatalf("logged %d commits, want %d", len(committedIDs), chaosCommits)
	}

	// Reopen database data directory and recover from WAL
	walPath := filepath.Join(dataDir, "wal", "vaultdb.wal")
	w, err := wal.Open(walPath)
	if err != nil {
		t.Fatalf("Failed to open WAL after crash: %v", err)
	}
	defer w.Close()

	txm := txmanager.NewManager()
	engine, err := storage.NewPageStorageEngine(dataDir, w, txm)
	if err != nil {
		t.Fatalf("Failed to open PageStorageEngine after crash: %v", err)
	}
	defer engine.Close()

	if err := engine.RecoverFromWAL(); err != nil {
		t.Fatalf("RecoverFromWAL failed after SIGKILL: %v", err)
	}

	// Verify durability and atomicity
	rows, err := engine.ReadCurrentRows("crash_db", "users")
	if err != nil {
		t.Fatalf("ReadCurrentRows failed after recovery: %v", err)
	}

	recoveredIDs := make(map[int64]bool)
	uncommittedFound := make([]int64, 0)

	for _, r := range rows {
		if len(r) != 2 || r[1] != fmt.Sprintf("committed_%v", r[0]) {
			t.Fatalf("invalid recovered record: %v", r)
		}
		if len(r) > 0 {
			if id, ok := r[0].(int64); ok {
				recoveredIDs[id] = true
				if id >= 900000 {
					uncommittedFound = append(uncommittedFound, id)
				}
			}
		}
	}

	// 1. Durability: All confirmed committed transaction records exist
	for commID := range committedIDs {
		if !recoveredIDs[commID] {
			t.Errorf("Durability failure: committed record ID %d missing from recovered database", commID)
		}
	}

	// 2. Atomicity / Undo: No uncommitted transaction records exist
	if len(uncommittedFound) > 0 {
		t.Errorf("Atomicity failure: found uncommitted record IDs in recovered database: %v", uncommittedFound)
	}

	// 3. Database recovers without panics or corrupt catalog errors
	count, err := engine.CountRows("crash_db", "users")
	if err != nil {
		t.Errorf("Catalog/Storage integrity check failed: CountRows returned error: %v", err)
	}
	if count != len(recoveredIDs) {
		t.Errorf("Catalog row count mismatch: CountRows returned %d, want %d", count, len(recoveredIDs))
	}
	if len(recoveredIDs) != len(committedIDs) || len(rows) != len(committedIDs) {
		t.Errorf("Durability failure: recovered rows count (%d) less than confirmed committed count (%d)", len(recoveredIDs), len(committedIDs))
	}

	t.Logf("Successfully verified crash recovery: %d confirmed committed records recovered (out of %d total recovered live rows), 0 uncommitted records found", len(committedIDs), len(recoveredIDs))
}

const chaosCommits = 64
const chaosPending = 100

func runCrashHelperProcess() {
	dataDir := os.Getenv("CHAOS_DATA_DIR")
	commPath := os.Getenv("CHAOS_COMM_PATH")
	if dataDir == "" || commPath == "" {
		os.Exit(1)
	}

	commFile, err := os.OpenFile(commPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		os.Exit(1)
	}
	defer commFile.Close()

	walPath := filepath.Join(dataDir, "wal", "vaultdb.wal")
	w, err := wal.Open(walPath)
	if err != nil {
		os.Exit(1)
	}
	defer w.Close()

	txm := txmanager.NewManager()
	engine, err := storage.NewPageStorageEngine(dataDir, w, txm)
	if err != nil {
		os.Exit(1)
	}
	defer engine.Close()

	dbName := "crash_db"
	tableName := "users"

	if err := engine.CreateDatabase(dbName); err != nil {
		os.Exit(1)
	}
	schema := storage.TableSchema{
		Name: tableName,
		Columns: []storage.ColumnSchema{
			{Name: "id", Type: "INT", PrimaryKey: true},
			{Name: "val", Type: "TEXT"},
		},
	}
	if err := engine.CreateTable(dbName, schema); err != nil {
		os.Exit(1)
	}

	done := make(chan error, 2)
	go func() {
		for id := int64(1); id <= chaosCommits; id++ {
			if n, err := engine.InsertRows(dbName, tableName, []storage.Row{{id, fmt.Sprintf("committed_%d", id)}}); err != nil || n != 1 {
				done <- fmt.Errorf("commit %d: %d rows, %v", id, n, err)
				return
			}
			if _, err := fmt.Fprintf(commFile, "%d\n", id); err != nil {
				done <- err
				return
			}
			if err := commFile.Sync(); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	go func() {
		for id := int64(900001); id <= 900000+chaosPending; id++ {
			if n, err := engine.InsertRowsUncommitted(dbName, tableName, []storage.Row{{id, fmt.Sprintf("uncommitted_%d", id)}}); err != nil || n != 1 {
				done <- fmt.Errorf("pending %d: %d rows, %v", id, n, err)
				return
			}
		}
		done <- nil
	}()
	for range 2 {
		if err := <-done; err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	if _, err := w.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("writes-ready")
	var hold [1]byte
	_, _ = os.Stdin.Read(hold[:])
	os.Exit(1)
}
