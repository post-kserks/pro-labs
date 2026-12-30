package vaultdb

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"vaultdb/internal/core/executor"
)

func pf29Open(tb testing.TB) *VaultDB {
	tb.Helper()
	db, err := Open(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	for _, sql := range []string{"CREATE DATABASE demo", "CREATE TABLE items (id INT PRIMARY KEY, qty INT)", "INSERT INTO items VALUES (1,10)"} {
		name := "demo"
		if sql == "CREATE DATABASE demo" {
			name = ""
		}
		if _, err := db.Query(name, sql); err != nil {
			tb.Fatal(err)
		}
	}
	return db
}

func BenchmarkPF29(b *testing.B) {
	db := pf29Open(b)
	ctx := context.Background()
	b.Run("QueryContext", func(b *testing.B) {
		if _, err := db.QueryContext(ctx, "demo", "SELECT qty FROM items WHERE id=1"); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			r, err := db.QueryContext(ctx, "demo", "SELECT qty FROM items WHERE id=1")
			if err != nil || len(r.Rows) != 1 || r.Rows[0][0] != "10" {
				b.Fatalf("result=%+v err=%v", r, err)
			}
		}
	})
	b.Run("SessionCreateClose", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			s := db.newQuerySession("demo")
			s.Close()
		}
	})
}

func TestPF29QueryContextIsolation(t *testing.T) {
	db := pf29Open(t)
	// Preparations and session variables in one shot must not be visible in another.
	if _, err := db.Query("demo", "SET synchronous_commit = 'off'"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin("demo")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if got := tx.session.GetVariable("synchronous_commit"); got != "on" {
		t.Fatalf("inherited one-shot variable: %q", got)
	}
	id := tx.session.ID()
	if _, err = tx.Query("INSERT INTO items VALUES (2,20)"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = db.QueryContext(ctx, "demo", "SELECT id FROM items"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				r, e := db.QueryContext(context.Background(), "demo", "SELECT id FROM items")
				if e != nil || fmt.Sprint(r.Rows) != "[[1]]" {
					t.Errorf("one-shot leaked transaction: %+v %v", r, e)
					return
				}
			}
		}()
	}
	wg.Wait()
	if tx.session.ID() != id {
		t.Fatal("transaction session changed")
	}
	if r, e := tx.Query("SELECT id FROM items ORDER BY id"); e != nil || fmt.Sprint(r.Rows) != "[[1] [2]]" {
		t.Fatalf("tx visibility: %+v %v", r, e)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.QueryContext(context.Background(), "demo", "SELECT id FROM items"); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed: %v", err)
	}
}

func TestPF29CloseWaitsForRunningQuery(t *testing.T) {
	db := pf29Open(t)
	bound, cancelBound := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancelBound()
	leave, err := db.TxManager.EnterStatement(bound)
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	ctx, cancel := context.WithCancel(bound)
	defer cancel()
	queryDone := make(chan error, 1)
	go func() { _, e := db.QueryContext(ctx, "demo", "SELECT qty FROM items WHERE id=1"); queryDone <- e }()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
running:
	for {
		for _, s := range executor.GlobalRegistry.GetActiveSessions() {
			if s.DBName == "demo" && s.State == executor.StateRunning && s.Query != "" {
				break running
			}
		}
		select {
		case e := <-queryDone:
			t.Fatalf("statement bypassed barrier: %v", e)
		case <-bound.Done():
			t.Fatal("query not registered")
		case <-ticker.C:
		}
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- db.Close() }()
	select {
	case e := <-closeDone:
		t.Fatalf("Close returned before active QueryContext: %v", e)
	case <-time.After(30 * time.Millisecond):
	}
	cancel()
	select {
	case e := <-queryDone:
		if !errors.Is(e, context.Canceled) {
			t.Fatalf("expected canceled wait: %v", e)
		}
	case <-bound.Done():
		t.Fatal("cancel did not return")
	}
	select {
	case e := <-closeDone:
		if e != nil {
			t.Fatal(e)
		}
	case <-bound.Done():
		t.Fatal("Close did not return")
	}
	if _, e := db.Query("demo", "SELECT qty FROM items"); !errors.Is(e, ErrClosed) {
		t.Fatalf("closed call: %v", e)
	}
}
