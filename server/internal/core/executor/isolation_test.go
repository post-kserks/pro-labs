package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
)

func expectIsolationRows(t *testing.T, session *Session, query string, want [][]string) {
	t.Helper()
	got := executeSQL(t, session, query).Rows
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: got %v, want %v", query, got, want)
	}
}

func TestBeginSnapshotAcrossReadPaths(t *testing.T) {
	newSession, _, _ := newTxStore(t)
	a, b := newSession(), newSession()
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)

	executeSQL(t, b, "INSERT INTO items VALUES (1, 'a', 10), (2, 'b', 20)")
	executeSQL(t, b, "CREATE INDEX items_id ON items (id)")
	executeSQL(t, b, "CREATE TABLE partners (id INT, qty INT)")
	executeSQL(t, b, "INSERT INTO partners VALUES (1, 100), (2, 200)")

	// B is already active at A's BEGIN, and A first reads after B commits.
	executeSQL(t, b, "BEGIN")
	executeSQL(t, b, "UPDATE items SET qty=11 WHERE id=1")
	executeSQL(t, b, "DELETE FROM items WHERE id=2")
	executeSQL(t, b, "INSERT INTO items VALUES (3, 'c', 30)")
	executeSQL(t, b, "UPDATE partners SET qty=101 WHERE id=1")
	executeSQL(t, a, "BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ")
	executeSQL(t, b, "COMMIT")

	indexQuery := "SELECT qty FROM items WHERE id=1"
	joinQuery := "SELECT i.qty, p.qty FROM items i JOIN partners p ON i.id=p.id ORDER BY i.id"
	expectIsolationRows(t, a, indexQuery, [][]string{{"10"}})
	expectIsolationRows(t, a, joinQuery, [][]string{{"10", "100"}, {"20", "200"}})
	expectIsolationRows(t, a, "SELECT COUNT(*) FROM (SELECT id FROM items) s", [][]string{{"2"}})

	executeSQL(t, b, "VACUUM items")
	executeSQL(t, b, "VACUUM partners")
	expectIsolationRows(t, a, indexQuery, [][]string{{"10"}})
	expectIsolationRows(t, a, joinQuery, [][]string{{"10", "100"}, {"20", "200"}})
	executeSQL(t, a, "UPDATE items SET qty=12 WHERE id=1")
	executeSQL(t, a, "INSERT INTO items VALUES (4, 'own', 40)")
	expectIsolationRows(t, a, "SELECT id, qty FROM items ORDER BY id", [][]string{{"1", "12"}, {"2", "20"}, {"4", "40"}})
	executeSQLExpectError(t, a, "COMMIT")
	if a.IsInTx() {
		t.Fatal("commit conflict leaked the transaction")
	}

	executeSQL(t, a, "BEGIN")
	expectIsolationRows(t, a, "SELECT id, qty FROM items ORDER BY id", [][]string{{"1", "11"}, {"3", "30"}})
	expectIsolationRows(t, a, joinQuery, [][]string{{"11", "101"}})
	executeSQL(t, a, "COMMIT")
}

func TestReadCommittedStatementSnapshot(t *testing.T) {
	newSession, _, _ := newTxStore(t)
	a, b := newSession(), newSession()
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)

	executeSQL(t, b, "INSERT INTO items VALUES (1, 'a', 10)")
	executeSQL(t, a, "BEGIN ISOLATION LEVEL READ COMMITTED")
	executeSQL(t, b, "BEGIN")
	executeSQL(t, b, "UPDATE items SET qty=20 WHERE id=1")
	expectIsolationRows(t, a, "SELECT qty FROM items", [][]string{{"10"}})
	executeSQL(t, b, "ROLLBACK")
	expectIsolationRows(t, a, "SELECT qty FROM items", [][]string{{"10"}})
	executeSQL(t, b, "UPDATE items SET qty=21 WHERE id=1")
	expectIsolationRows(t, a, "SELECT qty FROM items", [][]string{{"21"}})
	executeSQL(t, a, "INSERT INTO items VALUES (2, 'own', 2)")
	expectIsolationRows(t, a, "SELECT qty FROM items ORDER BY id", [][]string{{"21"}, {"2"}})
	executeSQL(t, a, "COMMIT")
	executeSQL(t, a, "BEGIN")
	if tx := a.GetActiveTx(); tx.Isolation != txmanager.RepeatableRead {
		t.Fatalf("BEGIN inherited the previous isolation level: %s", tx.Isolation)
	}
}

func TestColumnRewriteProtectsActiveSnapshot(t *testing.T) {
	for _, operation := range []struct {
		name, ddl string
		want      [][]string
	}{
		{"add_column", "ALTER TABLE items ADD COLUMN payload TEXT NOT NULL DEFAULT 'wide'", [][]string{{"1", "a", "20", "wide"}}},
		{"drop_column", "ALTER TABLE items DROP COLUMN name", [][]string{{"1", "20"}}},
	} {
		for _, level := range []txmanager.IsolationLevel{txmanager.RepeatableRead, txmanager.Serializable} {
			t.Run(operation.name+"/"+string(level), func(t *testing.T) {
				newSession, _, _ := newTxStore(t)
				reader, writer := newSession(), newSession()
				t.Cleanup(reader.Close)
				t.Cleanup(writer.Close)
				executeSQL(t, writer, "INSERT INTO items VALUES (1, 'a', 10)")
				executeSQL(t, writer, "CREATE INDEX items_qty ON items (qty)")
				executeSQL(t, reader, "BEGIN ISOLATION LEVEL "+string(level))
				executeSQL(t, writer, "UPDATE items SET qty=20 WHERE id=1")

				stmt, err := writer.Parse(operation.ddl)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := writer.Execute(stmt); !errors.Is(err, storage.ErrActiveSnapshot) {
					t.Fatalf("expected active snapshot error, got %v", err)
				}
				expectIsolationRows(t, reader, "SELECT * FROM items WHERE qty=10", [][]string{{"1", "a", "10"}})
				expectIsolationRows(t, writer, "SELECT * FROM items", [][]string{{"1", "a", "20"}})
				executeSQL(t, reader, "ROLLBACK")

				executeSQL(t, reader, "BEGIN ISOLATION LEVEL READ COMMITTED")
				executeSQL(t, writer, operation.ddl)
				expectIsolationRows(t, reader, "SELECT * FROM items", operation.want)
				executeSQL(t, reader, "COMMIT")
			})
		}
	}
}

func TestInsertSelectCapturesOwnRowsAtStatementSnapshot(t *testing.T) {
	newSession, _, _ := newTxStore(t)
	a, b := newSession(), newSession()
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)

	executeSQL(t, a, "BEGIN")
	executeSQL(t, a, "INSERT INTO items VALUES (1, 'source', 10)")
	executeSQL(t, a, "INSERT INTO items SELECT 2, name, qty FROM items WHERE id=1")
	executeSQL(t, a, "UPDATE items SET qty=qty+1 WHERE id=1")
	expectIsolationRows(t, a, "SELECT id, qty FROM items ORDER BY id", [][]string{{"1", "11"}, {"2", "10"}})
	expectIsolationRows(t, b, "SELECT COUNT(*) FROM items", [][]string{{"0"}})
	executeSQL(t, a, "COMMIT")
	expectIsolationRows(t, b, "SELECT id, qty FROM items ORDER BY id", [][]string{{"1", "11"}, {"2", "10"}})
}

func TestTransactionalUpsertOverlayMatchesCommitAfterSpill(t *testing.T) {
	newSession, manager, _ := newTxStore(t)
	manager.SpillDir = t.TempDir()
	manager.SpillThreshold = 1
	a, b := newSession(), newSession()
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)
	executeSQL(t, a, "CREATE TABLE stock (id INT PRIMARY KEY, qty INT)")
	executeSQL(t, a, "INSERT INTO stock VALUES (1, 10)")
	executeSQL(t, a, "BEGIN")
	executeSQL(t, a, "INSERT INTO stock VALUES (1, 20), (2, 30) ON CONFLICT (id) DO UPDATE SET qty=qty+1")
	executeSQL(t, a, "INSERT INTO stock VALUES (2, 40) ON CONFLICT (id) DO NOTHING")
	executeSQL(t, a, "INSERT OR REPLACE INTO stock VALUES (1, 50)")
	query := "SELECT id,qty FROM stock ORDER BY id"
	want := [][]string{{"1", "50"}, {"2", "30"}}
	expectIsolationRows(t, a, query, want)
	expectIsolationRows(t, b, query, [][]string{{"1", "10"}})
	executeSQL(t, a, "COMMIT")
	expectIsolationRows(t, b, query, want)
}

func TestSerializableRejectsWriteSkewAndAutocommitPhantoms(t *testing.T) {
	newSession, _, _ := newTxStore(t)
	a, b := newSession(), newSession()
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)

	executeSQL(t, a, "CREATE TABLE doctors (id INT, on_call INT)")
	executeSQL(t, a, "INSERT INTO doctors VALUES (1, 1), (2, 1)")
	for _, session := range []*Session{a, b} {
		executeSQL(t, session, "BEGIN TRANSACTION ISOLATION LEVEL SERIALIZABLE")
		expectIsolationRows(t, session, "SELECT COUNT(*) FROM doctors WHERE on_call=1", [][]string{{"2"}})
	}
	executeSQL(t, a, "UPDATE doctors SET on_call=0 WHERE id=1")
	executeSQL(t, b, "UPDATE doctors SET on_call=0 WHERE id=2")
	executeSQL(t, a, "COMMIT")
	commit, err := b.Parse("COMMIT")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Execute(commit); !errors.Is(err, txmanager.ErrTxConflict) {
		t.Fatalf("second COMMIT: want conflict, got %v", err)
	}
	expectIsolationRows(t, b, "SELECT COUNT(*) FROM doctors WHERE on_call=1", [][]string{{"1"}})

	executeSQL(t, a, "BEGIN ISOLATION LEVEL SERIALIZABLE")
	expectIsolationRows(t, a, "SELECT COUNT(*) FROM doctors WHERE on_call=1", [][]string{{"1"}})
	executeSQL(t, b, "INSERT INTO doctors VALUES (3, 1)")
	expectIsolationRows(t, a, "SELECT COUNT(*) FROM doctors WHERE on_call=1", [][]string{{"1"}})
	executeSQL(t, a, "INSERT INTO items VALUES (1, 'dependent', 1)")
	if _, err := a.Execute(commit); !errors.Is(err, txmanager.ErrTxConflict) {
		t.Fatalf("COMMIT after phantom: want conflict, got %v", err)
	}
	expectIsolationRows(t, b, "SELECT COUNT(*) FROM items", [][]string{{"0"}})
}

func TestTransactionCleanupAcrossRollbackCloseAndReset(t *testing.T) {
	newSession, manager, _ := newTxStore(t)
	manager.SpillDir = t.TempDir()
	manager.SpillThreshold = 1
	a, live := newSession(), newSession()
	t.Cleanup(a.Close)
	t.Cleanup(live.Close)
	executeSQL(t, a, "INSERT INTO items VALUES (10, 'lock target', 1)")
	executeSQL(t, live, "BEGIN")
	for i := 0; i < 1000; i++ {
		executeSQL(t, a, "BEGIN")
		executeSQL(t, a, "ROLLBACK")
	}
	if len(manager.ActiveTxs) != 1 || manager.OldestActiveXID() != live.GetActiveTx().ID {
		t.Fatalf("transaction registry after rollback: %v", manager.ActiveTxs)
	}

	executeSQL(t, a, "BEGIN")
	executeSQL(t, a, "SELECT id FROM items FOR UPDATE")
	executeSQL(t, a, "INSERT INTO items VALUES (1, 'spilled', 1)")
	xid := a.GetActiveTx().ID
	manager.AcquireSIREADLock(xid, txmanager.PredicateLock{
		Granularity: txmanager.RelationGranularity, DBName: "txdb", TableName: "items",
	})
	executeSQLExpectError(t, live, "SELECT id FROM items FOR UPDATE")
	if _, err := os.Stat(fmt.Sprintf("%s/tx_%d.tmp", manager.SpillDir, xid)); err != nil {
		t.Fatal(err)
	}
	a.Close()
	a.Close()

	executeSQL(t, live, "SELECT id FROM items FOR UPDATE")
	if manager.PredicateLocks.CheckConflict(live.GetActiveTx().ID, "txdb", "items", 0, 0) {
		t.Fatal("close leaked a row or predicate lock")
	}
	entries, err := os.ReadDir(manager.SpillDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("spill files after Close: %v, err %v", entries, err)
	}
	if len(manager.ActiveTxs) != 1 || manager.OldestActiveXID() != live.GetActiveTx().ID {
		t.Fatalf("close affected another transaction: %v", manager.ActiveTxs)
	}

	executeSQL(t, a, "BEGIN ISOLATION LEVEL READ COMMITTED")
	a.SetVariable("synchronous_commit", "off")
	a.Reset()
	if a.IsInTx() || a.GetVariable("synchronous_commit") != "on" || len(manager.ActiveTxs) != 1 {
		t.Fatal("Reset retained transaction state or settings")
	}
	executeSQL(t, live, "COMMIT")
	if len(manager.ActiveTxs) != 0 {
		t.Fatalf("commit leaked transaction: %v", manager.ActiveTxs)
	}
}

func TestBeginTimesOutWhilePublicationIsBlocked(t *testing.T) {
	newSession, manager, _ := newTxStore(t)
	a := newSession()
	t.Cleanup(a.Close)
	leave, err := manager.EnterStatement(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	a.SetQueryTimeout(20 * time.Millisecond)
	stmt, err := a.Parse("BEGIN ISOLATION LEVEL SERIALIZABLE")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := a.Execute(stmt)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline exceeded, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("BEGIN blocked after deadline")
	}
	if a.IsInTx() || len(manager.ActiveTxs) != 0 {
		t.Fatal("timed-out BEGIN registered a transaction")
	}
}
