package executor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vaultdb/internal/core/executor/types"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
)

func TestRLSActionAndRole(t *testing.T) {
	s := setupSession(t)
	seedHeroes(t, s)
	executeSQL(t, s, "ENABLE RLS ON heroes")
	executeSQL(t, s, "CREATE POLICY admin_read ON heroes FOR SELECT TO admin USING (TRUE)")
	s.SetUser("admin") // client-supplied PGWire user is not an authenticated role
	s.SetRole("reader")
	if rows := executeSQL(t, s, "SELECT id FROM heroes").Rows; len(rows) != 0 {
		t.Errorf("reader saw %v", rows)
	}
	s.SetRole("admin")
	if rows := executeSQL(t, s, "SELECT id FROM heroes").Rows; len(rows) != 4 {
		t.Errorf("admin saw %v", rows)
	}
	executeSQL(t, s, "CREATE POLICY read_all ON heroes FOR SELECT TO public USING (TRUE)")
	s.SetRole("reader")
	if n := executeSQL(t, s, "DELETE FROM heroes WHERE id=1").Affected; n != 0 {
		t.Errorf("read policy deleted %d rows", n)
	}
	if n := executeSQL(t, s, "UPDATE heroes SET level=99").Affected; n != 0 {
		t.Errorf("read policy updated %d rows", n)
	}
	executeSQL(t, s, "CREATE POLICY insert_only ON heroes FOR INSERT TO public USING (id = 5)")
	requireRLSWriteError(t, s, "INSERT INTO heroes (id,name,level) VALUES (99,'other',10)")
	executeSQL(t, s, "INSERT INTO heroes (id,name,level) VALUES (5,'allowed',10)")
	expectIsolationRows(t, s, "SELECT id FROM heroes ORDER BY id", [][]string{{"1"}, {"2"}, {"3"}, {"4"}, {"5"}})
}

func requireRLSWriteError(t *testing.T, s *Session, sql string) {
	t.Helper()
	stmt, err := parser.Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Execute(stmt); err == nil || !strings.Contains(err.Error(), "RLS") {
		t.Fatalf("%s: expected RLS rejection, got %v", sql, err)
	}
}

func TestRLSNewRow(t *testing.T) {
	for _, tx := range []bool{false, true} {
		t.Run(fmt.Sprintf("tx_%t", tx), func(t *testing.T) {
			s := setupSession(t)
			executeSQL(t, s, "CREATE TABLE guarded (id INT PRIMARY KEY, v INT)")
			executeSQL(t, s, "INSERT INTO guarded VALUES (1,1),(2,9)")
			executeSQL(t, s, "ENABLE RLS ON guarded")
			executeSQL(t, s, "CREATE POLICY limited ON guarded FOR ALL TO public USING (v < 5)")
			if tx {
				executeSQL(t, s, "BEGIN")
			}
			for _, sql := range []string{
				"INSERT INTO guarded VALUES (3,1),(4,9)",
				"INSERT INTO guarded SELECT 3,9",
				"UPDATE guarded SET v=9 WHERE id=1",
				"INSERT INTO guarded VALUES (2,1) ON CONFLICT (id) DO UPDATE SET v=2",
				"INSERT INTO guarded VALUES (1,1) ON CONFLICT (id) DO UPDATE SET v=8",
			} {
				requireRLSWriteError(t, s, sql)
			}
			if tx {
				ops, err := s.GetActiveTx().ReadOps()
				if err != nil || len(ops) != 0 {
					t.Fatalf("rejected mutations queued: %v %v", ops, err)
				}
			}
			expectIsolationRows(t, s, "SELECT id,v FROM guarded ORDER BY id", [][]string{{"1", "1"}})
			executeSQL(t, s, "UPDATE guarded SET v=2")
			executeSQL(t, s, "INSERT INTO guarded VALUES (3,3)")
			expectIsolationRows(t, s, "SELECT id,v FROM guarded ORDER BY id", [][]string{{"1", "2"}, {"3", "3"}})
			if tx {
				executeSQL(t, s, "COMMIT")
			}
			executeSQL(t, s, "CREATE POLICY reveal ON guarded FOR SELECT TO public USING (TRUE)")
			expectIsolationRows(t, s, "SELECT id,v FROM guarded ORDER BY id", [][]string{{"1", "2"}, {"2", "9"}, {"3", "3"}})
		})
	}
}

func TestMutationPredicateSimpleAllocations(t *testing.T) {
	schema := &storage.TableSchema{Name: "items", Columns: []storage.ColumnSchema{{Name: "id", Type: "INT"}}}
	where, err := parser.ParseExpression("id = 1")
	if err != nil {
		t.Fatal(err)
	}
	matches, err := types.PrepareMutationPredicate(&ExecutionContext{}, "db", "items", schema, where, "UPDATE")
	if err != nil {
		t.Fatal(err)
	}
	row := storage.Row{int64(1)}
	allocs := testing.AllocsPerRun(5, func() {
		for range 1000 {
			if ok, err := matches(row); !ok || err != nil {
				t.Fatalf("id=1: %v %v", ok, err)
			}
		}
	})
	if allocs != 0 {
		t.Fatalf("1000 simple predicates allocated %.0f times", allocs)
	}
}

func TestRLSMigrationAndReopen(t *testing.T) {
	dir := t.TempDir()
	t.Run("legacy", func(t *testing.T) {
		s, store, _ := openCTEDB(t, dir)
		seedCTEDim(t, s)
		executeSQL(t, s, "ENABLE RLS ON dim")
		// The previous serializer omitted FOR. A missing operation must never
		// turn a historical SELECT policy into write access.
		if err := store.AddPolicy("perf", "dim", storage.RLSPolicy{Name: "legacy", ToUser: "public", UsingExpr: "TRUE"}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("migrate", func(t *testing.T) {
		s, _, _ := openCTEDB(t, dir)
		if got := executeSQL(t, s, "SELECT id FROM dim").Rows; len(got) != 0 {
			t.Fatalf("legacy policy granted access: %v", got)
		}
		requireRLSWriteError(t, s, "INSERT INTO dim VALUES (101,1)")
		executeSQL(t, s, "CREATE POLICY read_v2 ON dim FOR SELECT TO reader USING (id = 2)")
		if _, err := parser.Parse("CREATE POLICY invalid ON dim FOR UNKNOWN TO public USING (TRUE)"); err == nil {
			t.Fatal("invalid FOR accepted")
		}
	})
	for i := 1; i <= 2; i++ {
		t.Run(fmt.Sprintf("reopen_%d", i), func(t *testing.T) {
			s, store, _ := openCTEDB(t, dir)
			schema, err := store.GetTableSchema("perf", "dim")
			if err != nil || len(schema.Policies) != 2 || schema.Policies[1].Action != "SELECT" || schema.Policies[1].ToUser != "reader" {
				t.Fatalf("schema: %+v %v", schema, err)
			}
			if got := executeSQL(t, s, "SELECT id FROM dim").Rows; len(got) != 0 {
				t.Fatalf("unknown role read %v", got)
			}
			s.SetRole("reader")
			expectIsolationRows(t, s, "SELECT id FROM dim", [][]string{{"2"}})
			if n := executeSQL(t, s, "DELETE FROM dim").Affected; n != 0 {
				t.Fatalf("deleted %d", n)
			}
			if n, err := store.CountRows("perf", "dim"); err != nil || n != 100 {
				t.Fatalf("dim count %d %v", n, err)
			}
		})
	}
}

func TestRLSAlternatePaths(t *testing.T) {
	s := setupSession(t)
	executeSQL(t, s, "CREATE TABLE guarded (id INT PRIMARY KEY, v INT)")
	executeSQL(t, s, "INSERT INTO guarded VALUES (1,9),(2,2)")
	executeSQL(t, s, "CREATE TABLE src (id INT, v INT)")
	executeSQL(t, s, "INSERT INTO src VALUES (1,1),(2,3)")
	executeSQL(t, s, "ENABLE RLS ON guarded")
	executeSQL(t, s, "CREATE POLICY limited ON guarded FOR ALL TO public USING (v < 5)")
	if r := executeSQL(t, s, "HISTORY guarded WHERE id > 0"); len(r.Rows) != 1 || r.Rows[0][2] != "2" {
		t.Fatalf("history: %v", r.Rows)
	}
	if r := executeSQL(t, s, "EXPLAIN ANALYZE SELECT id FROM guarded"); !strings.Contains(r.Message, "Actual Rows: 1") {
		t.Fatalf("stats: %s", r.Message)
	}
	requireRLSWriteError(t, s, "TRUNCATE TABLE guarded")
	if err := os.WriteFile(filepath.Join(s.Storage().DataDir(), "rls-in.csv"), []byte("3,1\n4,9\n"), 0600); err != nil {
		t.Fatal(err)
	}
	requireRLSWriteError(t, s, "COPY guarded FROM 'rls-in.csv' WITH (FORMAT CSV)")
	executeSQL(t, s, "COPY guarded TO 'rls-out.csv' WITH (FORMAT CSV)")
	data, err := os.ReadFile(filepath.Join(s.Storage().DataDir(), "rls-out.csv"))
	if err != nil || strings.TrimSpace(string(data)) != "2,2" {
		t.Fatalf("COPY TO: %q %v", data, err)
	}
	requireRLSWriteError(t, s, "MERGE INTO guarded USING src AS s ON guarded.id=s.id WHEN MATCHED THEN UPDATE SET v=9")
	executeSQL(t, s, "MERGE INTO guarded USING src AS s ON guarded.id=s.id WHEN MATCHED THEN UPDATE SET v=s.v")
	executeSQL(t, s, "MERGE INTO src USING guarded AS g ON src.id=g.id WHEN MATCHED THEN UPDATE SET v=4")
	expectIsolationRows(t, s, "SELECT id,v FROM src ORDER BY id", [][]string{{"1", "1"}, {"2", "4"}})
	executeSQL(t, s, "CREATE POLICY reveal ON guarded FOR SELECT TO public USING (TRUE)")
	expectIsolationRows(t, s, "SELECT id,v FROM guarded ORDER BY id", [][]string{{"1", "9"}, {"2", "3"}})
}
