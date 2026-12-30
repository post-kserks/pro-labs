package executor

import (
	"strings"
	"testing"

	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
)

// A parsed expression is not a cached decision. Repeated SQL across sessions,
// rows, roles, data snapshots and policy changes must observe their own context.
func TestPF26SQLRoleSnapshotPolicyScope(t *testing.T) {
	newSession, _, _ := newTxStore(t)
	a, b := newSession(), newSession()
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)
	executeSQL(t, b, "INSERT INTO items VALUES (1,'a',10),(2,'b',20)")
	executeSQL(t, b, "ENABLE RLS ON items")
	executeSQL(t, b, "CREATE POLICY reader_small ON items FOR SELECT TO reader USING (qty < 15)")
	executeSQL(t, b, "CREATE POLICY writer_all ON items FOR ALL TO writer USING (TRUE)")
	a.SetRole("reader")
	b.SetRole("writer")
	const q = "SELECT id FROM items ORDER BY id"
	executeSQL(t, a, "BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ")
	expectIsolationRows(t, a, q, [][]string{{"1"}})
	executeSQL(t, b, "UPDATE items SET qty=25 WHERE id=1")
	// Same query and same policy, different role and snapshot.
	expectIsolationRows(t, b, q, [][]string{{"1"}, {"2"}})
	expectIsolationRows(t, a, q, [][]string{{"1"}})
	executeSQL(t, a, "ROLLBACK")
	if got := executeSQL(t, a, q).Rows; len(got) != 0 {
		t.Fatalf("fresh snapshot read %v", got)
	}
	executeSQL(t, b, "CREATE POLICY reader_two ON items FOR SELECT TO reader USING (id = 2)")
	expectIsolationRows(t, a, q, [][]string{{"2"}})
	a.SetRole("writer")
	expectIsolationRows(t, a, q, [][]string{{"1"}, {"2"}})
	a.SetRole("reader")
	expectIsolationRows(t, a, q, [][]string{{"2"}})
}

func TestPF26SQLLazyInvalidPolicy(t *testing.T) {
	newSession, _, store := newTxStore(t)
	s := newSession()
	t.Cleanup(s.Close)
	executeSQL(t, s, "INSERT INTO items VALUES (1,'a',1)")
	executeSQL(t, s, "ENABLE RLS ON items")
	executeSQL(t, s, "CREATE POLICY first ON items FOR ALL TO public USING (id = 1)")
	// Simulate malformed persisted policy (DDL's parser normally rejects it).
	if err := store.AddPolicy("txdb", "items", storage.RLSPolicy{Name: "malformed", ToUser: "public", Action: "ALL", UsingExpr: "("}); err != nil {
		t.Fatal(err)
	}
	expectIsolationRows(t, s, "SELECT id FROM items", [][]string{{"1"}})
	// First policy allows id=1 and therefore does not parse the second policy.
	if n := executeSQL(t, s, "UPDATE items SET qty=7 WHERE id=1").Affected; n != 1 {
		t.Fatalf("updated %d", n)
	}
	// Must reach the malformed policy for the new row. Rejection must be atomic.
	stmt, err := parser.Parse("INSERT INTO items VALUES (1,'allowed',2),(2,'denied',3)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Execute(stmt); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("expected malformed policy, got %v", err)
	}
	expectIsolationRows(t, s, "SELECT qty FROM items", [][]string{{"7"}})
}
