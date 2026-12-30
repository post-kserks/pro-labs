package executor

import (
	"strings"
	"testing"

	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
)

func TestDDLRejectsUnpublishableConstraintDefinitions(t *testing.T) {
	session := setupSession(t)
	defer session.Close()
	executeSQL(t, session, "CREATE TABLE parents (a INT, b INT, PRIMARY KEY (a, b))")
	executeSQL(t, session, "CREATE TABLE items (id INT, parent_id INT)")
	for _, sql := range []string{
		"CREATE TABLE bad_check (qty INT, CHECK (qty > 0 garbage))",
		"ALTER TABLE items ADD CONSTRAINT bad_check CHECK (id > 0 garbage)",
	} {
		if _, err := session.Parse(sql); err == nil {
			t.Errorf("parser accepted CHECK with trailing tokens: %q", sql)
		}
	}
	for _, tc := range []struct{ sql, why string }{
		{"CREATE TABLE bad_fk (parent_id INT, FOREIGN KEY (parent_id, PARENT_ID) REFERENCES parents (a, b))", "duplicate column"},
		{"ALTER TABLE items ADD CONSTRAINT bad_fk FOREIGN KEY (parent_id, PARENT_ID) REFERENCES parents (a, b)", "duplicate column"},
		{"CREATE TABLE bad_ref (id INT, parent_id INT, FOREIGN KEY (id, parent_id) REFERENCES parents (a, A))", "requires a primary or unique key"},
		{"ALTER TABLE items ADD CONSTRAINT bad_ref FOREIGN KEY (id, parent_id) REFERENCES parents (a, A)", "requires a primary or unique key"},
	} {
		statement, err := session.Parse(tc.sql)
		if err != nil {
			t.Fatalf("unexpected parser failure for %q: %v", tc.sql, err)
		}
		if _, err = session.Execute(statement); err == nil || !strings.Contains(err.Error(), tc.why) {
			t.Errorf("expect DDL rejection %q for %q, got %v", tc.why, tc.sql, err)
		}
	}
	store := session.Storage()
	for _, name := range []string{"bad_check", "bad_fk", "bad_ref"} {
		if store.TableExists("mydb", name) {
			t.Errorf("published table %q after rejected DDL", name)
		}
	}
	schema, err := store.GetTableSchema("mydb", "items")
	if err != nil || len(schema.Constraints) != 0 {
		t.Fatalf("child schema changed after rejected ALTER: %+v, %v", schema, err)
	}
	executeSQL(t, session, "ALTER TABLE items ADD CONSTRAINT valid_fk FOREIGN KEY (id, parent_id) REFERENCES parents (a, b)")
}

func TestRecoveryKeepsUsableLegacyForeignKeyWithRepeatedChildColumn(t *testing.T) {
	dir := t.TempDir()
	open := func() (*Session, *storage.PageStorageEngine) {
		t.Helper()
		manager := txmanager.NewManager()
		engine, err := storage.NewPageStorageEngine(dir, nil, manager)
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.RecoverFromWAL(); err != nil {
			engine.Close()
			t.Fatal(err)
		}
		return NewSession(engine, nil, manager, nil), engine
	}
	session, engine := open()
	executeSQL(t, session, "CREATE DATABASE demo")
	executeSQL(t, session, "USE demo")
	executeSQL(t, session, "CREATE TABLE parents (a INT, b INT, PRIMARY KEY (a, b))")
	executeSQL(t, session, "INSERT INTO parents VALUES (7, 7), (8, 9)")
	// Older ALTER could persist repeated child columns. The DML still
	// binds this key as (parent_id, parent_id) to the composite parent key.
	err := engine.CreateTable("demo", storage.TableSchema{
		Name: "items", Columns: []storage.ColumnSchema{{Name: "parent_id", Type: "INT"}},
		Constraints: []storage.TableConstraint{{
			Name: "legacy_fk", Type: "FOREIGN_KEY", Columns: []string{"parent_id", "parent_id"},
			RefTable: "parents", RefCols: []string{"a", "b"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	session.Close()
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}

	session, engine = open()
	executeSQL(t, session, "USE demo")
	executeSQL(t, session, "INSERT INTO items VALUES (7)")
	executeSQLExpectError(t, session, "INSERT INTO items VALUES (8)")
	session.Close()
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}

	session, engine = open()
	defer session.Close()
	defer engine.Close()
	executeSQL(t, session, "USE demo")
	expectIsolationRows(t, session, "SELECT parent_id FROM items", [][]string{{"7"}})
}
