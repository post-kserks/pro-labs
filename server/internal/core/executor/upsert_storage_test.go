package executor

import "testing"

func TestUpsertWritesMixedBatch(t *testing.T) {
	s := setupSession(t)
	defer s.Close()
	executeSQL(t, s, "CREATE TABLE stock (id INT PRIMARY KEY, qty INT)")
	executeSQL(t, s, "INSERT INTO stock VALUES (1, 10)")
	result := executeSQL(t, s, "INSERT INTO stock VALUES (1, 20), (2, 30) ON CONFLICT (id) DO UPDATE SET qty=qty")
	if result.Affected != 2 {
		t.Fatalf("affected = %d, want one update and one insert", result.Affected)
	}
	expectIsolationRows(t, s, "SELECT id,qty FROM stock ORDER BY id", [][]string{{"1", "20"}, {"2", "30"}})
}

func TestUpsertRejectsAmbiguousConflictAndRollsBackInsert(t *testing.T) {
	s := setupSession(t)
	defer s.Close()
	executeSQL(t, s, "CREATE TABLE stock (id INT, qty INT)")
	executeSQL(t, s, "INSERT INTO stock VALUES (1, 10), (1, 20)")
	executeSQLExpectError(t, s, "INSERT INTO stock VALUES (2, 30), (1, 40) ON CONFLICT (id) DO UPDATE SET qty=qty")
	expectIsolationRows(t, s, "SELECT id,qty FROM stock ORDER BY qty", [][]string{{"1", "10"}, {"1", "20"}})
}
