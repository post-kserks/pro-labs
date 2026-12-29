package vaultdb

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"vaultdb/internal/core/executor"
	"vaultdb/internal/core/metrics"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
	"vaultdb/internal/core/wal"
)

func fixture(t *testing.T) (*VaultDB, *executor.Session, *executor.Session) {
	t.Helper()
	d, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { d.Close() })
	if _, e = d.Query("", "CREATE DATABASE demo"); e != nil {
		t.Fatal(e)
	}
	session := func() *executor.Session {
		s := executor.NewSession(d.Storage, d.Metrics, d.TxManager, d.Broadcaster)
		s.SetCurrentDatabase("demo")
		t.Cleanup(s.Close)
		return s
	}
	a, b := session(), session()
	run(t, a, "CREATE TABLE items (id INT PRIMARY KEY, qty INT)")
	run(t, a, "INSERT INTO items VALUES (1, 10)")
	return d, a, b
}
func run(t *testing.T, s *executor.Session, q string) string {
	t.Helper()
	p, e := s.Parse(q)
	if e != nil {
		t.Fatal(q, e)
	}
	r, e := s.Execute(p)
	if e != nil {
		t.Fatal(q, e)
	}
	return fmt.Sprint(r.Rows)
}
func expectRows(t *testing.T, s *executor.Session, q, w string) {
	t.Helper()
	if g := run(t, s, q); g != w {
		t.Errorf("%s got %s want %s", q, g, w)
	}
}
func TestReviewAlias(t *testing.T) {
	_, a, b := fixture(t)
	expectRows(t, a, "SELECT id AS x FROM items WHERE id=1", "[[1]]")
	q := "SELECT qty AS x FROM items WHERE id=1"
	expectRows(t, b, q, "[[10]]")
	expectRows(t, a, q, "[[10]]")
}
func TestReviewFreshness(t *testing.T) {
	_, a, b := fixture(t)
	q := "SELECT qty FROM items WHERE id=1"
	expectRows(t, a, q, "[[10]]")
	run(t, b, "UPDATE items SET qty=20 WHERE id=1")
	expectRows(t, b, q, "[[20]]")
	expectRows(t, a, q, "[[20]]")
}
func TestReviewEmbedded(t *testing.T) {
	d, a, _ := fixture(t)
	for _, q := range []string{"BEGIN", "INSERT INTO items VALUES (2,20)", "ROLLBACK"} {
		_, e := d.Query("demo", q)
		if e != nil {
			t.Error(q, e)
		}
	}
	expectRows(t, a, "SELECT id FROM items WHERE id=2", "[]")
}
func TestReviewSnapshot(t *testing.T) {
	_, a, b := fixture(t)
	run(t, a, "BEGIN")
	q := "SELECT qty FROM items WHERE id=1"
	expectRows(t, a, q, "[[10]]")
	run(t, b, "UPDATE items SET qty=20 WHERE id=1")
	expectRows(t, a, q, "[[10]]")
}
func TestReviewIsolationSyntax(t *testing.T) {
	_, a, _ := fixture(t)
	run(t, a, "BEGIN TRANSACTION ISOLATION LEVEL SERIALIZABLE;")
}
func TestReviewActive(t *testing.T) {
	d, a, _ := fixture(t)
	for i := 0; i < 10; i++ {
		run(t, a, "BEGIN")
		run(t, a, "ROLLBACK")
	}
	if n := len(d.TxManager.ActiveTxs); n != 0 {
		t.Errorf("active after 10 rollbacks: %d", n)
	}
}

// Interpose at the storage boundary without changing the engine or its return values.
type reviewHook struct {
	storage.StorageEngine
	before func()
}

func (h reviewHook) InsertRows(db, table string, rows []storage.Row) (int, error) {
	h.before()
	return h.StorageEngine.InsertRows(db, table, rows)
}
func TestReviewUnique(t *testing.T) {
	d, a, b := fixture(t)
	run(t, a, "CREATE TABLE uq (k TEXT UNIQUE)")
	q := "INSERT INTO uq VALUES ('x')"
	entered := false
	a = executor.NewSession(reviewHook{d.Storage, func() { entered = true; run(t, b, q) }}, d.Metrics, d.TxManager, d.Broadcaster)
	defer a.Close()
	a.SetCurrentDatabase("demo")
	p, e := a.Parse(q)
	if e != nil {
		t.Fatal(e)
	}
	_, e = a.Execute(p)
	if !entered {
		t.Fatal("hook missed")
	}
	t.Log("outer insert error", e)
	expectRows(t, b, "SELECT k FROM uq", "[[x]]")
}
func TestReviewJoin(t *testing.T) {
	_, a, b := fixture(t)
	run(t, a, "CREATE TABLE partners (pid INT, ref INT)")
	run(t, a, "CREATE TABLE orders (oid INT)")
	run(t, a, "INSERT INTO partners VALUES (1,7),(2,8)")
	run(t, a, "INSERT INTO orders VALUES (7)")
	q := "SELECT items.id FROM items INNER JOIN partners ON items.id=partners.pid INNER JOIN orders ON partners.ref=orders.oid"
	expectRows(t, a, q, "[[1]]")
	run(t, a, "ANALYZE partners")
	run(t, a, "ANALYZE orders")
	expectRows(t, b, q, "[[1]]")
}
func TestReviewCrash(t *testing.T) {
	if dir := os.Getenv("VAULTDB_REVIEW_CHILD_DIR"); dir != "" {
		w, e := wal.Open(filepath.Join(dir, "wal", "vaultdb.wal"))
		if e != nil {
			t.Fatal(e)
		}
		m := txmanager.NewManager()
		engine, e := storage.NewPageStorageEngine(dir, w, m)
		if e != nil {
			t.Fatal(e)
		}
		e = engine.RecoverFromWAL()
		if e != nil {
			t.Fatal(e)
		}
		n := 0
		h := reviewHook{engine, func() {
			n++
			if n == 2 {
				os.Exit(73)
			}
		}}
		a := executor.NewSession(h, metrics.New(), m, executor.NewBroadcaster())
		a.SetWAL(w)
		a.SetCurrentDatabase("demo")
		run(t, a, "BEGIN")
		run(t, a, "INSERT INTO items VALUES (1,10)")
		run(t, a, "INSERT INTO items VALUES (2,20)")
		run(t, a, "COMMIT")
		t.Fatal("hook missed")
	}
	dir := t.TempDir()
	d, e := Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = d.Query("", "CREATE DATABASE demo"); e != nil {
		t.Fatal(e)
	}
	if _, e = d.Query("demo", "CREATE TABLE items (id INT PRIMARY KEY, qty INT)"); e != nil {
		t.Fatal(e)
	}
	if e = d.Close(); e != nil {
		t.Fatal(e)
	}
	c := exec.Command(os.Args[0], "-test.run=^TestReviewCrash$")
	c.Env = append(os.Environ(), "VAULTDB_REVIEW_CHILD_DIR="+dir)
	out, err := c.CombinedOutput()
	if c.ProcessState.ExitCode() != 73 {
		t.Fatalf("%v %s", err, out)
	}
	r, e := Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	rows, e := r.Query("demo", "SELECT * FROM items")
	if e != nil {
		t.Fatal(e)
	}
	if len(rows.Rows) != 0 {
		t.Errorf("recovered before second insert: %v", rows.Rows)
	}
}
