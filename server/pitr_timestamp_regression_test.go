package vaultdb

import (
	"path/filepath"
	"testing"
	"time"
	"vaultdb/internal/core/wal"
)

func TestReviewSQLCommitHasPITRTimestamp(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{"CREATE DATABASE sample", "CREATE TABLE t (id INT)", "INSERT INTO t VALUES (1)"} {
		if _, err := db.Query("sample", q); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := db.journal.Recover()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.OpType == wal.OpCommit {
			found = true
			p, er := wal.DecodeWALPayload(e.Payload, e.OpType)
			if er != nil {
				t.Fatal(er)
			}
			c, ok := p.(wal.CommitPayload)
			if !ok || c.Timestamp == 0 {
				t.Fatal("durable SQL commit has no usable timestamp for PITR")
			}
		}
	}
	if !found {
		t.Fatal("no SQL commit found")
	}
}

func TestSQLCommitTimestampAndPITRBoundary(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{"CREATE DATABASE sample", "CREATE TABLE t (id INT PRIMARY KEY)", "INSERT INTO t VALUES (1)"} {
		if _, err = db.Query("sample", q); err != nil {
			t.Fatal(err)
		}
	}
	baseline, err := db.journal.Recover()
	if err != nil {
		t.Fatal(err)
	}
	var firstTx, lastTx uint64
	var firstTime, lastTime int64
	for i, async := range []bool{false, true} {
		tx, err := db.Begin("sample")
		if err != nil {
			t.Fatal(err)
		}
		if async {
			tx.session.SetVariable("synchronous_commit", "off")
		}
		q := "INSERT INTO t VALUES (2)"
		if i == 1 {
			q = "INSERT INTO t VALUES (3)"
		}
		if _, err = tx.Query(q); err != nil {
			t.Fatal(err)
		}
		lower := time.Now().UnixNano()
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
		upper := time.Now().UnixNano()
		entries, err := db.journal.Recover()
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, e := range entries[len(baseline):] {
			if e.OpType != wal.OpCommit {
				continue
			}
			p, err := wal.DecodeWALPayload(e.Payload, e.OpType)
			if err != nil {
				t.Fatal(err)
			}
			c, ok := p.(wal.CommitPayload)
			if !ok || c.Timestamp < lower || c.Timestamp > upper {
				t.Fatalf("commit timestamp outside decision window: %+v [%d,%d]", p, lower, upper)
			}
			n++
			if i == 0 && firstTx == 0 {
				firstTx = e.TxID
				firstTime = c.Timestamp
			}
			if i == 1 && lastTx == 0 {
				lastTx = e.TxID
				lastTime = c.Timestamp
			}
		}
		if n == 0 {
			t.Fatal("no commit in explicit transaction")
		}
		baseline = entries
	}
	if firstTime >= lastTime {
		t.Fatalf("fixture expected ordered timestamps: %d / %d", firstTime, lastTime)
	}
	entries, err := db.journal.RestoreAsOf("", filepath.Join(dir, "wal"), time.Unix(0, lastTime))
	if err != nil {
		t.Fatal(err)
	}
	foundFirst, foundLast := false, false
	for _, e := range entries {
		if e.OpType == wal.OpCommit {
			if e.TxID == firstTx {
				foundFirst = true
			}
			if e.TxID == lastTx {
				foundLast = true
			}
		}
	}
	if !foundFirst || foundLast {
		t.Fatalf("PITR prefix: earlier=%v target=%v", foundFirst, foundLast)
	}
}
