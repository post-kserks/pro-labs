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
				"SELECT id FROM protected WHERE id = 1",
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

func TestRLSCycleOnReachedRows(t *testing.T) {
	newSession := func(second bool) *Session {
		session := setupSession(t)
		executeSQL(t, session, "INSERT INTO heroes VALUES (1,'Aragorn',10,TRUE,9.8,'King')")
		if second {
			executeSQL(t, session, "INSERT INTO heroes VALUES (2,'Legolas',9,TRUE,9.5,'Archer')")
		}
		executeSQL(t, session, "ENABLE RLS ON heroes")
		executeSQL(t, session, "CREATE POLICY visible ON heroes FOR ALL TO public USING (id = 1)")
		executeSQL(t, session, "CREATE POLICY cycle ON heroes FOR ALL TO public USING (EXISTS (SELECT 1 FROM heroes))")
		return session
	}
	expectIsolationRows(t, newSession(false), "SELECT id FROM heroes", [][]string{{"1"}})
	session := newSession(true)
	for _, pred := range []string{"id = 1", "id != 2", "id < 2", "id <= 1"} {
		expectIsolationRows(t, session, "SELECT id FROM heroes WHERE "+pred, [][]string{{"1"}})
	}
	expectRLSRecursion(t, session, "SELECT id FROM heroes WHERE id = 2", "heroes")
	expectRLSRecursion(t, session, "SELECT id FROM heroes", "heroes")
	// A user expression cannot be pushed ahead of policy evaluation.
	expectRLSRecursion(t, session, "SELECT id FROM heroes WHERE ABS(id) = 1", "heroes")
}

func TestRLSPolicyCannotReadCallerScope(t *testing.T) {
	s := setupSession(t)
	seedHeroes(t, s)
	executeSQL(t, s, "CREATE TABLE guarded (id INT)")
	executeSQL(t, s, "INSERT INTO guarded VALUES (1)")
	executeSQL(t, s, "ENABLE RLS ON guarded")
	// Persisted policy names cannot bind to a WITH relation belonging to the caller.
	executeSQL(t, s, "CREATE POLICY local_ref ON guarded FOR ALL TO public USING (EXISTS (SELECT 1 FROM offered))")
	if rows := executeSQL(t, s, "WITH offered AS (SELECT 1 AS id) SELECT id FROM guarded").Rows; len(rows) != 0 {
		t.Fatalf("caller WITH exposed rows: %v", rows)
	}
	// Nor can a policy reach through the inner SELECT into the caller's row.
	executeSQL(t, s, "CREATE POLICY outer_ref ON guarded FOR ALL TO public USING (level = 10)")
	if rows := executeSQL(t, s, "SELECT id FROM heroes WHERE EXISTS (SELECT 1 FROM guarded)").Rows; len(rows) != 0 {
		t.Fatalf("caller row exposed rows: %v", rows)
	}
}
