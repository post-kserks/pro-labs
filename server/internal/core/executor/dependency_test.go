package executor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
	"vaultdb/internal/core/wal"
)

// Ensure a negative test exercises executor validation, not a syntax error.
func requireConstraintError(t *testing.T, s *Session, query, contains string) {
	t.Helper()
	stmt, err := parser.Parse(query)
	if err != nil {
		t.Fatalf("parse %q: %v", query, err)
	}
	if _, err := s.Execute(stmt); err == nil || !strings.Contains(strings.ToLower(err.Error()), contains) {
		t.Fatalf("%q: got %v, want %q", query, err, contains)
	}
}

func TestCreateTableConstraintsSurviveRecovery(t *testing.T) {
	dir := t.TempDir()
	open := func() (*Session, *storage.PageStorageEngine) {
		m := txmanager.NewManager()
		w, err := wal.Open(filepath.Join(dir, "db.wal"))
		if err != nil {
			t.Fatal(err)
		}
		e, err := storage.NewPageStorageEngine(dir, w, m)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.RecoverFromWAL(); err != nil {
			t.Fatal(err)
		}
		s := NewSession(e, nil, m, nil)
		s.SetCurrentDatabase("demo")
		return s, e
	}
	s, e := open()
	if err := e.CreateDatabase("demo"); err != nil {
		t.Fatal(err)
	}
	executeSQL(t, s, "CREATE TABLE owners (region INT, code INT, PRIMARY KEY (region, code))")
	executeSQL(t, s, "CREATE TABLE records (id INT PRIMARY KEY, area INT, owner_id INT, qty INT, CONSTRAINT fk_owner FOREIGN KEY(area,owner_id) REFERENCES owners(region,code) ON DELETE RESTRICT, UNIQUE(area,qty), CHECK(qty>0))")
	executeSQL(t, s, "CREATE TABLE details (item INT REFERENCES records(id) ON DELETE CASCADE)")
	executeSQL(t, s, "INSERT INTO owners VALUES (1,1),(1,2)")
	executeSQL(t, s, "INSERT INTO records VALUES (1,1,1,8)")
	executeSQL(t, s, "INSERT INTO details VALUES (1)")
	for i := 0; i < 2; i++ {
		requireConstraintError(t, s, "INSERT INTO owners VALUES (1,2)", "duplicate")
		requireConstraintError(t, s, "INSERT INTO owners VALUES (1,NULL)", "not null")
		requireConstraintError(t, s, "INSERT INTO records VALUES (2,1,1,8)", "duplicate")
		requireConstraintError(t, s, "INSERT INTO records VALUES (2,1,1,-1)", "check")
		requireConstraintError(t, s, "INSERT INTO records VALUES (2,1,99,1)", "foreign key")
		requireConstraintError(t, s, "INSERT INTO details VALUES (9)", "foreign key")
		requireConstraintError(t, s, "DELETE FROM owners WHERE code=1", "foreign key")
		for _, q := range []string{"DROP TABLE owners", "TRUNCATE TABLE owners", "ALTER TABLE owners DROP COLUMN code", "ALTER TABLE owners RENAME COLUMN code TO new_code", "ALTER TABLE owners RENAME TO new_owners"} {
			requireConstraintError(t, s, q, "foreign key")
		}
		requireConstraintError(t, s, "ALTER TABLE records DROP COLUMN owner_id", "constraint")
		requireConstraintError(t, s, "ALTER TABLE records RENAME COLUMN qty TO n", "check")
		remediationRows(t, s, "SELECT * FROM records", "[[1 1 1 8]]")
		if i == 0 {
			s.Close()
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
			s, e = open()
		}
	}
	defer e.Close()
	defer s.Close()
	executeSQL(t, s, "DELETE FROM records WHERE id=1")
	remediationRows(t, s, "SELECT * FROM details", "[]")
	executeSQL(t, s, "DELETE FROM owners WHERE code=1")
}

func TestAlterColumnPreservesConstraints(t *testing.T) {
	s := setupSession(t)
	defer s.Close()
	requireConstraintError(t, s, "CREATE TABLE invalid_pk (a INT PRIMARY KEY, b INT PRIMARY KEY)", "multiple primary")
	executeSQL(t, s, "CREATE TABLE pairs (a INT, b INT, PRIMARY KEY(a,b))")
	executeSQL(t, s, "INSERT INTO pairs VALUES (1,1),(1,2)")
	requireConstraintError(t, s, "ALTER TABLE pairs DROP COLUMN b", "composite primary")
	executeSQL(t, s, "ALTER TABLE pairs RENAME COLUMN b TO k")
	requireConstraintError(t, s, "INSERT INTO pairs VALUES (1,2)", "duplicate")
	requireConstraintError(t, s, "ALTER TABLE pairs ADD COLUMN qty INT NOT NULL", "not null")
	executeSQL(t, s, "ALTER TABLE pairs ADD COLUMN qty INT NOT NULL DEFAULT 7")
	executeSQL(t, s, "INSERT INTO pairs (a,k) VALUES (1,3)")
	requireConstraintError(t, s, "INSERT INTO pairs VALUES (1,4,NULL)", "not null")
	remediationRows(t, s, "SELECT * FROM pairs ORDER BY k", "[[1 1 7] [1 2 7] [1 3 7]]")
}

func TestForeignKeyDefinitionRequiresCandidateKey(t *testing.T) {
	s := setupSession(t)
	defer s.Close()
	executeSQL(t, s, "CREATE TABLE parents (n INT)")
	requireConstraintError(t, s, "CREATE TABLE children (p INT REFERENCES parents(n))", "unique")
	if s.executor.storage.TableExists("mydb", "children") {
		t.Fatal("failed CREATE published table")
	}
	executeSQL(t, s, "CREATE UNIQUE INDEX uq_parent ON parents(n)")
	executeSQL(t, s, "CREATE TABLE children (p INT REFERENCES parents(n))")
	requireConstraintError(t, s, "DROP INDEX uq_parent", "foreign key")
	executeSQL(t, s, "DROP TABLE children")
	executeSQL(t, s, "DROP INDEX uq_parent")
}

func TestImportedRowsRespectForeignKeys(t *testing.T) {
	s := setupSession(t)
	defer s.Close()
	executeSQL(t, s, "CREATE TABLE parents (id INT PRIMARY KEY)")
	executeSQL(t, s, "INSERT INTO parents VALUES (1)")
	executeSQL(t, s, "CREATE TABLE children (id INT PRIMARY KEY, p INT REFERENCES parents(id), CHECK(p>0))")
	executeSQL(t, s, "INSERT INTO children VALUES (1,1)")
	executeSQL(t, s, "CREATE TABLE inbound (id INT, p INT)")
	executeSQL(t, s, "INSERT INTO inbound VALUES (1,99)")
	for _, query := range []string{
		"MERGE INTO children USING inbound AS s ON children.id = s.id WHEN MATCHED THEN UPDATE SET p = s.p",
		"MERGE INTO children USING inbound AS s ON children.id = s.p WHEN NOT MATCHED THEN INSERT (id, p) VALUES (s.p, s.p)",
		"INSERT INTO children SELECT p,p FROM inbound",
	} {
		requireConstraintError(t, s, query, "foreign key")
	}
	file := filepath.Join(s.executor.storage.DataDir(), "input.csv")
	if err := os.WriteFile(file, []byte("2,1\n3,99\n"), 0600); err != nil {
		t.Fatal(err)
	}
	requireConstraintError(t, s, "COPY children FROM 'input.csv' WITH (FORMAT CSV)", "foreign key")
	remediationRows(t, s, "SELECT * FROM children", "[[1 1]]")
}
