package executor

import (
	"fmt"
	"strings"
	"testing"

	"vaultdb/internal/core/parser"
)

func TestCTEMaterializationPreservesExistingTable(t *testing.T) {
	for _, test := range []struct {
		name   string
		query  string
		inline bool
	}{
		{"regular", "WITH heroes AS (SELECT 1 AS id) SELECT * FROM heroes", false},
		{"inline", "WITH heroes AS (SELECT 1 AS id) SELECT * FROM heroes", true},
		{"recursive", "WITH RECURSIVE heroes(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM heroes WHERE id<3) SELECT * FROM heroes", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := setupSession(t)
			seedHeroes(t, session)
			stmt, err := parser.Parse(test.query)
			if err != nil {
				t.Fatal(err)
			}
			if test.inline {
				with := stmt.(*parser.CTEStatement)
				body := *with.Body.(*parser.SelectStatement)
				body.CTEs = with.CTEs
				stmt = &body
			}
			if _, err := session.Execute(stmt); err == nil || !strings.Contains(err.Error(), "conflicts with an existing table") {
				t.Errorf("expected a CTE name collision, got %v", err)
			}
			rows := executeSQL(t, session, "SELECT name FROM heroes ORDER BY id").Rows
			if len(rows) != 4 || rows[0][0] != "Aragorn" || rows[3][0] != "Boromir" {
				t.Fatalf("existing table changed: %v", rows)
			}
		})
	}
}

func TestCTEMaterializationCleansUpAfterErrors(t *testing.T) {
	for _, test := range []struct {
		name  string
		query string
	}{
		{"later CTE", "WITH staged AS (SELECT 1 AS n), broken AS (SELECT * FROM absent) SELECT * FROM staged"},
		{"temp insert", "WITH staged AS (SELECT 1 AS n), broken(a,b) AS (SELECT n FROM staged) SELECT * FROM staged"},
		{"recursive member", "WITH RECURSIVE staged(n) AS (SELECT 1 UNION ALL SELECT n FROM absent) SELECT * FROM staged"},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := setupSession(t)
			stmt, err := parser.Parse(test.query)
			if err != nil {
				t.Fatal(err)
			}
			_, err = session.Execute(stmt)
			if err == nil || (test.name == "temp insert" && !strings.Contains(err.Error(), "expected 2 columns, got 1")) {
				t.Fatalf("unexpected materialization outcome: %v", err)
			}
			executeSQLExpectError(t, session, "SELECT * FROM staged")
			executeSQL(t, session, "CREATE TABLE staged (n INT)")
		})
	}
}

// A query-local row is no longer constrained by the physical heap page size.
// Verify the old 9000-byte case against both the input and a direct projection.
func TestCTEMaterializationWideValue(t *testing.T) {
	s := setupSession(t)
	value := strings.Repeat("x", 9000)
	sql := "SELECT '" + value + "' AS n"
	direct := executeSQL(t, s, sql)
	local := executeSQL(t, s, "WITH staged AS ("+sql+") SELECT * FROM staged")
	for _, got := range []*Result{direct, local} {
		if len(got.Columns) != 1 || got.Columns[0] != "n" || len(got.Rows) != 1 || len(got.Rows[0]) != 1 || got.Rows[0][0] != value {
			t.Fatal("9000-byte literal changed")
		}
	}
	if local.Schema == nil || local.Schema.Columns[0].Type != "TEXT" {
		t.Fatalf("wide column type: %v", local.Schema)
	}
	executeSQL(t, s, "CREATE TABLE staged (n INT)")
}

func TestCTEQueryScope(t *testing.T) {
	s := setupSession(t)
	seedHeroes(t, s)
	executeSQL(t, s, "ENABLE RLS ON heroes")
	executeSQL(t, s, "CREATE POLICY active ON heroes FOR ALL TO public USING (level >= 9)")
	for _, tc := range []struct{ sql, want string }{
		{"WITH q(k,v) AS (SELECT id,name FROM heroes), r AS (SELECT q.v AS hero, h.level AS lvl FROM q JOIN heroes h ON h.id=q.k) SELECT hero,lvl FROM r ORDER BY lvl", "[[Legolas 9] [Aragorn 10]]"},
		{"WITH q AS (SELECT id FROM heroes) SELECT h.name FROM heroes h JOIN q ON h.id=q.id ORDER BY h.id", "[[Aragorn] [Legolas]]"},
		{"WITH q AS (SELECT id FROM heroes WHERE level=9) SELECT name FROM heroes WHERE id IN (SELECT id FROM q)", "[[Legolas]]"},
		{"WITH q AS (SELECT 1 AS id), inner_q AS (WITH q AS (SELECT 2 AS id) SELECT id FROM q) SELECT q.id, i.id FROM q CROSS JOIN inner_q i", "[[1 2]]"},
		{"WITH RECURSIVE q(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM q WHERE n<4) SELECT n FROM q ORDER BY n", "[[1] [2] [3] [4]]"},
		{"WITH RECURSIVE q(n) AS (SELECT 1 UNION ALL SELECT n FROM q) SELECT n FROM q", "[[1]]"},
	} {
		t.Run(tc.sql, func(t *testing.T) {
			stmt, err := parser.Parse(tc.sql)
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				got, err := s.Execute(stmt)
				if err != nil {
					t.Fatal(err)
				}
				if fmt.Sprint(got.Rows) != tc.want {
					t.Fatalf("run %d: %v want %s", i, got.Rows, tc.want)
				}
				executeSQLExpectError(t, s, "SELECT * FROM q")
			}
		})
	}
	executeSQLExpectError(t, s, "WITH q AS (SELECT 1 AS id), q AS (SELECT 2 AS id) SELECT * FROM q")
	executeSQLExpectError(t, s, "WITH RECURSIVE q(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM q) SELECT n FROM q")
	executeSQL(t, s, "CREATE TABLE q (id INT)")
}

func TestCTETransactionSnapshots(t *testing.T) {
	sessions, _, _ := newTxStore(t)
	a, b := sessions(), sessions()
	defer a.Close()
	defer b.Close()
	executeSQL(t, b, "INSERT INTO items VALUES (1,'first',10)")
	executeSQL(t, a, "BEGIN")
	executeSQL(t, b, "UPDATE items SET qty=20")
	executeSQL(t, b, "BEGIN")
	executeSQL(t, a, "INSERT INTO items VALUES (2,'own',30)")
	const sql = "WITH q AS (SELECT id,qty FROM items) SELECT i.id,q.qty FROM items i JOIN q ON i.id=q.id ORDER BY i.id"
	for range 2 {
		expectIsolationRows(t, a, sql, [][]string{{"1", "10"}, {"2", "30"}})
		expectIsolationRows(t, b, sql, [][]string{{"1", "20"}})
		executeSQLExpectError(t, b, "SELECT * FROM q")
	}
	executeSQL(t, a, "ROLLBACK")
	executeSQL(t, b, "ROLLBACK")
}
