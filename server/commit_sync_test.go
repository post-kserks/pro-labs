package vaultdb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"vaultdb/internal/core/wal"
	"vaultdb/internal/testutil"
)

func TestEmbeddedCommitSync(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("explicit=%t/failure=%t", explicit, fail), func(t *testing.T) {
				testEmbeddedCommitSync(t, explicit, fail, false)
			})
		}
	}
}

func TestEmbeddedCommitInterrupted(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("explicit=%t/failure=%t", explicit, fail), func(t *testing.T) {
				testEmbeddedCommitSync(t, explicit, fail, true)
			})
		}
	}
}

func testEmbeddedCommitSync(t *testing.T, explicit, fail, interrupted bool) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "wal", "vaultdb.wal")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	file := &testutil.CommitWALFile{File: f}
	w, err := wal.OpenFile(path, file)
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	db, err := openWithWAL(dir, w)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close embedded DB: %v", err)
		}
	})
	if _, err = db.Query("", "CREATE DATABASE demo"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Query("demo", "CREATE TABLE items (id INT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const sql = "INSERT INTO items VALUES (1)"
	commit := func() error { _, err := db.QueryContext(ctx, "demo", sql); return err }
	var tx *Tx
	if explicit {
		tx, err = db.Begin("demo")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.QueryContext(ctx, sql); err != nil {
			t.Fatal(err)
		}
		commit = tx.Commit
	}
	// Setup writes audit records in the same journal as the user transaction.
	baseline, err := w.Recover()
	if err != nil {
		t.Fatal(err)
	}
	var injected error
	if fail {
		injected = errors.New("injected WAL sync failure")
	}
	entered, release := file.BlockNextSync(injected)
	defer release()
	done := make(chan error, 1)
	go func() { done <- commit() }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("returned before Sync: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Sync never entered")
	}

	var closed chan error
	if interrupted {
		cancel()
		closed = make(chan error, 1)
		closeStarted := make(chan struct{})
		go func() {
			close(closeStarted)
			closed <- db.Close()
		}()
		select {
		case <-closeStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("Close did not start")
		}
	}
	select {
	case err := <-done:
		t.Fatalf("commit returned during Sync: %v", err)
	case err := <-closed:
		t.Fatalf("Close returned during Sync: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("commit did not return after Sync")
	}
	if fail {
		if !errors.Is(err, ErrCommitUnknown) || !errors.Is(err, injected) {
			t.Fatalf("expected unknown outcome and original error, got %v", err)
		}
		if !interrupted {
			if _, err = db.Query("demo", "INSERT INTO items VALUES (2)"); !errors.Is(err, ErrCommitUnknown) {
				t.Fatalf("write after failed Sync: %v", err)
			}
		}
	} else if err != nil {
		t.Fatalf("successful Sync returned %v", err)
	}
	if tx != nil {
		if err := tx.Commit(); !errors.Is(err, ErrTxDone) {
			t.Fatalf("repeated Commit: %v", err)
		}
		if err := tx.Rollback(); !errors.Is(err, ErrTxDone) {
			t.Fatalf("Rollback after Commit: %v", err)
		}
	}
	if interrupted {
		select {
		case err = <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("Close did not finish after Sync")
		}
	} else {
		err = db.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	requireEmbeddedCommitRecords(t, path, len(baseline))
	// Close syncs the decision record that the test file accepted. A failed
	// decision Sync can therefore leave a committed transaction on reopen.
	for attempt := 1; attempt <= 2; attempt++ {
		t.Run(fmt.Sprintf("reopen_%d", attempt), func(t *testing.T) {
			reopened, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := reopened.Close(); err != nil {
					t.Errorf("close recovered DB: %v", err)
				}
			})
			for _, sql := range []string{"SELECT id FROM items", "SELECT id FROM items WHERE id = 1"} {
				result, err := reopened.Query("demo", sql)
				if err != nil || fmt.Sprint(result.Rows) != "[[1]]" {
					t.Fatalf("%s after reopen %d: %+v, %v", sql, attempt, result, err)
				}
			}
		})
	}
}

func requireEmbeddedCommitRecords(t *testing.T, path string, baseline int) {
	t.Helper()
	journal, err := wal.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := journal.Close(); err != nil {
			t.Errorf("close WAL after inspection: %v", err)
		}
	}()
	testutil.RequireCommitWALRecords(t, journal, baseline, true)
}
