package executor

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
	"vaultdb/internal/core/wal"
)

func TestAlterAddConstraintsValidateExistingRowsAndPreserveHistory(t *testing.T) {
	dir := t.TempDir()
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	open := func() (*Session, *storage.PageStorageEngine) {
		t.Helper()
		manager := txmanager.NewManager()
		journal, err := wal.Open(filepath.Join(dir, "constraints.wal"))
		require(err)
		engine, err := storage.NewPageStorageEngine(dir, journal, manager)
		require(err)
		require(engine.RecoverFromWAL())
		return NewSession(engine, nil, manager, nil), engine
	}

	session, engine := open()
	executeSQL(t, session, "CREATE DATABASE demo")
	executeSQL(t, session, "USE demo")
	executeSQL(t, session, "CREATE TABLE parents (id INT PRIMARY KEY)")
	executeSQL(t, session, "CREATE TABLE items (id INT PRIMARY KEY, parent_id INT, qty INT)")
	executeSQL(t, session, "CREATE UNIQUE INDEX qty_idx ON items (qty)")
	executeSQL(t, session, "INSERT INTO items VALUES (1, 7, -2)")
	before := engine.CurrentTxID()
	check := "ALTER TABLE items ADD CONSTRAINT positive_qty CHECK (qty > 0)"
	foreign := "ALTER TABLE items ADD CONSTRAINT item_parent FOREIGN KEY (parent_id) REFERENCES parents (id)"
	executeSQLExpectError(t, session, check)
	executeSQLExpectError(t, session, foreign)
	expectIsolationRows(t, session, "SELECT parent_id,qty FROM items", [][]string{{"7", "-2"}})
	schema, err := engine.GetTableSchema("demo", "items")
	require(err)
	if len(schema.Constraints) != 0 {
		t.Fatalf("rejected constraints were published: %v", schema.Constraints)
	}

	executeSQL(t, session, "UPDATE items SET qty=2 WHERE id=1")
	executeSQL(t, session, "INSERT INTO parents VALUES (7)")
	history, err := engine.RowHistory("demo", "items", int64(1))
	require(err)
	if len(history) != 2 {
		t.Fatalf("fixture has %d row versions, want 2", len(history))
	}
	executeSQL(t, session, check)

	indexes := filepath.Join(dir, "pagedb", "demo", "items", ".indexes.json")
	require(os.Rename(indexes, indexes+".saved"))
	require(os.Mkdir(indexes, 0700))
	statement, err := session.Parse(foreign)
	require(err)
	_, err = session.Execute(statement)
	var ioErr *os.PathError
	if !errors.As(err, &ioErr) || ioErr.Path != indexes {
		t.Fatalf("want index metadata read failure, got %v", err)
	}
	schema, err = engine.GetTableSchema("demo", "items")
	require(err)
	if len(schema.Constraints) != 1 || schema.Constraints[0].Name != "positive_qty" {
		t.Fatalf("failed publication changed schema: %v", schema.Constraints)
	}
	require(os.Remove(indexes))
	require(os.Rename(indexes+".saved", indexes))
	executeSQL(t, session, foreign)

	verify := func(session *Session, engine *storage.PageStorageEngine) {
		t.Helper()
		schema, err := engine.GetTableSchema("demo", "items")
		require(err)
		if len(schema.Constraints) != 2 || schema.Constraints[0].Type != "CHECK" || schema.Constraints[1].Type != "FOREIGN_KEY" {
			t.Fatalf("missing constraints: %v", schema.Constraints)
		}
		expectIsolationRows(t, session, "SELECT qty FROM items WHERE qty=2", [][]string{{"2"}})
		executeSQLExpectError(t, session, "INSERT INTO items VALUES (2, 7, -3)")
		executeSQLExpectError(t, session, "INSERT INTO items VALUES (2, 8, 3)")
		executeSQLExpectError(t, session, "INSERT INTO items VALUES (2, 7, 2)")
		executeSQLExpectError(t, session, "DELETE FROM parents WHERE id=7")
		idx, ok := engine.GetIndex("demo", "items", "qty_idx")
		if !ok || !idx.IsUnique() {
			t.Fatal("unique index did not survive the schema swap")
		}
		versions, err := engine.RowHistory("demo", "items", int64(1))
		require(err)
		if !reflect.DeepEqual(versions, history) {
			t.Fatalf("got history %v, want %v", versions, history)
		}
		past, err := engine.ReadRowsAsOf("demo", "items", before)
		require(err)
		if !reflect.DeepEqual(past, []storage.Row{{int64(1), int64(7), int64(-2)}}) {
			t.Fatalf("historical rows after ADD CONSTRAINT: %v", past)
		}
	}

	verify(session, engine)
	session.Close()
	require(engine.Close())

	session, engine = open()
	defer session.Close()
	defer engine.Close()
	executeSQL(t, session, "USE demo")
	verify(session, engine)
}

func TestAlterAddConstraintsRejectUnsupportedDefinitionsOnEmptyTables(t *testing.T) {
	session := setupSession(t)
	defer session.Close()
	executeSQL(t, session, "CREATE TABLE parents (id INT PRIMARY KEY)")
	executeSQL(t, session, "CREATE TABLE items (id INT, parent_id INT)")
	executeSQLExpectError(t, session, "ALTER TABLE items ADD CONSTRAINT bad_column CHECK (missing > 0)")
	executeSQLExpectError(t, session, "ALTER TABLE items ADD CONSTRAINT bad_query CHECK (id = (SELECT id FROM parents))")
	executeSQLExpectError(t, session, "ALTER TABLE items ADD CONSTRAINT bad_ref FOREIGN KEY (parent_id) REFERENCES parents (missing)")
	executeSQLExpectError(t, session, "ALTER TABLE items ADD CONSTRAINT bad_arity FOREIGN KEY (id, parent_id) REFERENCES parents (id)")
	executeSQL(t, session, "ALTER TABLE items ADD CONSTRAINT valid_id CHECK (id IS NOT NULL)")
	executeSQLExpectError(t, session, "INSERT INTO items VALUES (NULL, 1)")
}
