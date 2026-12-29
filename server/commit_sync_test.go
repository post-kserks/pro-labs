package vaultdb

import (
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
				defer db.Close()
				if _, err = db.Query("", "CREATE DATABASE demo"); err != nil {
					t.Fatal(err)
				}
				if _, err = db.Query("demo", "CREATE TABLE items (id INT PRIMARY KEY)"); err != nil {
					t.Fatal(err)
				}
				const sql = "INSERT INTO items VALUES (1)"
				commit := func() error { _, err := db.Query("demo", sql); return err }
				if explicit {
					tx, err := db.Begin("demo")
					if err != nil {
						t.Fatal(err)
					}
					if _, err = tx.Query(sql); err != nil {
						t.Fatal(err)
					}
					commit = tx.Commit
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
				select {
				case err := <-done:
					t.Fatalf("returned during Sync: %v", err)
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
					if _, err = db.Query("demo", "INSERT INTO items VALUES (2)"); err == nil {
						t.Fatal("accepted write after failed Sync")
					}
				} else if err != nil {
					t.Fatal(err)
				}
				if err = db.Close(); err != nil {
					t.Fatal(err)
				}
				// The test file did accept the decision record. Close now syncs it.
				// A retry after this particular failure would duplicate the operation.
				db, err = Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				result, err := db.Query("demo", "SELECT id FROM items")
				if err != nil || fmt.Sprint(result.Rows) != "[[1]]" {
					t.Fatalf("after recovery: %+v, %v", result, err)
				}
			})
		}
	}
}
