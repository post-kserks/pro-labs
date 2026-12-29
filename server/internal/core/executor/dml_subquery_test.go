package executor

import (
	"fmt"
	"testing"
)

func TestDMLSubqueriesReadStatementSnapshot(t *testing.T) {
	session := setupSession(t)
	executeSQL(t, session, "CREATE TABLE items (id INT, v INT)")
	executeSQL(t, session, "INSERT INTO items VALUES (1,10),(2,20),(3,30)")

	for _, step := range []struct {
		sql      string
		affected int
		wantRows string
	}{
		{"UPDATE items SET v = (SELECT v FROM items ORDER BY v DESC LIMIT 1) + 1", 3, "[[1 31] [2 31] [3 31]]"},
		{"UPDATE items SET v = 99 WHERE id = (SELECT id FROM items ORDER BY id DESC LIMIT 1)", 1, "[[1 31] [2 31] [3 99]]"},
		{"DELETE FROM items WHERE id = (SELECT id FROM items ORDER BY id LIMIT 1)", 1, "[[2 31] [3 99]]"},
	} {
		if got := executeSQL(t, session, step.sql).Affected; got != step.affected {
			t.Fatalf("%s affected %d rows, want %d", step.sql, got, step.affected)
		}
		if got := fmt.Sprint(executeSQL(t, session, "SELECT id, v FROM items ORDER BY id").Rows); got != step.wantRows {
			t.Fatalf("after %s, got %s, want %s", step.sql, got, step.wantRows)
		}
	}
}
