package vaultdb

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"vaultdb/internal/core/executor"
)

func TestAcceptanceEmbeddedInterruptedStatementPreservesTx(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Query("", "CREATE DATABASE demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query("demo", "CREATE TABLE items (id INT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin("demo")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Query("INSERT INTO items VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	sessionID := tx.session.ID()

	bounded, end := context.WithTimeout(context.Background(), 4*time.Second)
	defer end()
	leave, err := db.TxManager.EnterStatement(bounded)
	if err != nil {
		t.Fatal(err)
	}
	held := true
	defer func() {
		if held {
			leave()
		}
	}()
	ctx, cancel := context.WithCancel(bounded)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := tx.QueryContext(ctx, "INSERT INTO items VALUES (2)")
		finished <- err
	}()

	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
running:
	for {
		for _, session := range executor.GlobalRegistry.GetActiveSessions() {
			if session.ID == sessionID && session.State == executor.StateRunning {
				break running
			}
		}
		select {
		case err := <-finished:
			t.Fatalf("statement bypassed held barrier: %v", err)
		case <-poll.C:
		case <-bounded.Done():
			t.Fatal("statement did not begin")
		}
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected statement context cancellation: %v", err)
		}
	case <-bounded.Done():
		t.Fatal("canceled statement did not return under the held barrier")
	}
	leave()
	held = false

	for _, live := range []bool{true, false} {
		var got *Result
		if live {
			got, err = tx.Query("SELECT id FROM items")
		} else {
			got, err = db.Query("demo", "SELECT id FROM items")
		}
		want := "[[1]]"
		if !live {
			want = "[]"
		}
		if err != nil || fmt.Sprint(got.Rows) != want {
			t.Fatalf("live handle %t, rows=%+v err=%v, want %s", live, got, err, want)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got, err := reopened.Query("demo", "SELECT id FROM items"); err != nil || fmt.Sprint(got.Rows) != "[[1]]" {
		t.Fatalf("rows after reopen: %+v, error: %v", got, err)
	}
}
