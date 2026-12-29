package executor

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"vaultdb/internal/core/parser"
)

func TestRLSRecursivePolicies(t *testing.T) {
	for _, tt := range []struct {
		name     string
		policies []string
	}{
		{
			name: "self reference with alias",
			policies: []string{
				"CREATE POLICY p ON protected FOR ALL TO public USING (EXISTS (SELECT 1 FROM protected AS p_alias))",
			},
		},
		{
			name: "mutual references through join",
			policies: []string{
				"CREATE POLICY p ON protected FOR ALL TO public USING (id IN (SELECT id FROM peer))",
				"ENABLE RLS ON peer",
				"CREATE POLICY q ON peer FOR ALL TO public USING (EXISTS (SELECT 1 FROM heroes h JOIN protected p ON h.id = p.id))",
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			session := setupSession(t)
			session.SetQueryTimeout(time.Second)
			seedHeroes(t, session)
			executeSQL(t, session, "CREATE TABLE protected (id INT, v INT)")
			executeSQL(t, session, "INSERT INTO protected VALUES (1, 10), (2, 20)")
			executeSQL(t, session, "CREATE TABLE peer (id INT)")
			executeSQL(t, session, "INSERT INTO peer VALUES (1), (2)")
			executeSQL(t, session, "ENABLE RLS ON protected")
			for _, policy := range tt.policies {
				executeSQL(t, session, policy)
			}

			original, err := session.Storage().ReadCurrentRows("mydb", "protected")
			if err != nil {
				t.Fatal(err)
			}
			for _, sql := range []string{
				"SELECT id FROM protected",
				"SELECT (SELECT id FROM protected LIMIT 1) FROM heroes",
				"UPDATE protected SET v = 99",
				"DELETE FROM protected",
			} {
				expectRLSRecursion(t, session, sql, "protected")
			}

			executeSQL(t, session, "BEGIN")
			expectRLSRecursion(t, session, "UPDATE protected SET v = 99", "protected")
			expectRLSRecursion(t, session, "DELETE FROM protected", "protected")
			ops, err := session.GetActiveTx().ReadOps()
			if err != nil || len(ops) != 0 {
				t.Fatalf("rejected mutations left pending operations: %v, %v", ops, err)
			}
			executeSQL(t, session, "ROLLBACK")

			rows, err := session.Storage().ReadCurrentRows("mydb", "protected")
			if err != nil || !reflect.DeepEqual(rows, original) {
				t.Fatalf("protected rows changed: %v, %v", rows, err)
			}
			expectRLSRecursion(t, session, "UPDATE heroes SET level = 99 RETURNING (SELECT id FROM protected LIMIT 1)", "protected")
			if got := fmt.Sprint(executeSQL(t, session, "SELECT level FROM heroes ORDER BY id").Rows); got != "[[10] [9] [8] [5]]" {
				t.Fatalf("UPDATE with failed nested policy published rows: %s", got)
			}
		})
	}
}

func expectRLSRecursion(t *testing.T, session *Session, sql, table string) {
	t.Helper()
	stmt, err := parser.Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.Execute(stmt); err == nil || !strings.Contains(err.Error(), "recursive RLS policy on mydb."+table) {
		t.Fatalf("%s: expected recursion error on %s, got %v", sql, table, err)
	}
}

func TestRLSNonRecursiveNestedPolicies(t *testing.T) {
	session := setupSession(t)
	seedHeroes(t, session)
	executeSQL(t, session, "CREATE TABLE allowed (name TEXT, id INT)")
	executeSQL(t, session, "INSERT INTO allowed VALUES ('élu', 1), ('hidden', 2)")
	executeSQL(t, session, "ENABLE RLS ON allowed")
	executeSQL(t, session, "CREATE POLICY visible ON allowed FOR ALL TO public USING (name = 'élu')")
	executeSQL(t, session, "ENABLE RLS ON heroes")
	executeSQL(t, session, `CREATE POLICY allowed_ids ON heroes FOR ALL TO public USING (
		id IN (SELECT id FROM allowed WHERE name = 'élu')
	)`)
	if got := fmt.Sprint(executeSQL(t, session, "SELECT id, name FROM heroes").Rows); got != "[[1 Aragorn]]" {
		t.Fatalf("nested policy visibility: %s", got)
	}

	// A satisfied earlier policy short-circuits row visibility.
	executeSQL(t, session, "CREATE POLICY unused ON allowed FOR ALL TO public USING (EXISTS (SELECT 1 FROM allowed))")
	if got := fmt.Sprint(executeSQL(t, session, "SELECT id FROM allowed WHERE id = 1").Rows); got != "[[1]]" {
		t.Fatalf("earlier policy result: %s", got)
	}
}
