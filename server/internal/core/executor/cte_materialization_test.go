package executor

import (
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
		{"temp insert", "WITH staged AS (SELECT '" + strings.Repeat("x", 9000) + "' AS n) SELECT * FROM staged"},
		{"recursive member", "WITH RECURSIVE staged(n) AS (SELECT 1 UNION ALL SELECT n FROM absent) SELECT * FROM staged"},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := setupSession(t)
			executeSQLExpectError(t, session, test.query)
			executeSQL(t, session, "CREATE TABLE staged (n INT)")
		})
	}
}
