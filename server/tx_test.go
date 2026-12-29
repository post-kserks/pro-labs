package vaultdb

import (
	"context"
	"errors"
	"testing"
)

func TestEmbeddedTransactionLifecycle(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Query("", "CREATE DATABASE demo"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Query("demo", "CREATE TABLE items (id INT PRIMARY KEY, qty INT)"); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"BEGIN", "ROLLBACK", "COMMIT", "SAVEPOINT nested"} {
		if _, err = db.Query("demo", sql); !errors.Is(err, ErrTxControl) {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	begin := func() *Tx {
		t.Helper()
		tx, err := db.Begin("demo")
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	insert := func(tx *Tx, sql string) {
		t.Helper()
		if _, err := tx.Query(sql); err != nil {
			t.Fatal(err)
		}
	}
	a, b := begin(), begin()
	if _, err = a.Query("COMMIT"); !errors.Is(err, ErrTxControl) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = a.QueryContext(ctx, "INSERT INTO items VALUES (9,90)"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	insert(a, "INSERT INTO items VALUES (1,10)")
	insert(b, "INSERT INTO items VALUES (2,20)")
	if err = a.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err = a.Commit(); !errors.Is(err, ErrTxDone) {
		t.Fatal(err)
	}
	if err = b.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err = b.Query("SELECT * FROM items"); !errors.Is(err, ErrTxDone) {
		t.Fatal(err)
	}
	c := begin()
	insert(c, "INSERT INTO items VALUES (3,30)")
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if err = c.Commit(); !errors.Is(err, ErrTxDone) {
		t.Fatal(err)
	}
	if _, err = db.Begin("demo"); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if _, err = db.Query("demo", "SELECT * FROM items"); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	res, err := reopened.Query("demo", "SELECT id,qty FROM items")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0] != "2" || res.Rows[0][1] != "20" {
		t.Fatalf("after rollback, commit, close: %v", res.Rows)
	}
}
