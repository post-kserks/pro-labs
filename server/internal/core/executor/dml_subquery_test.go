package executor

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"vaultdb/internal/core/parser"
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

// Pause exactly at the first nested SELECT, while the parent owns the write
// barrier. Enter the real SQL runner after its deadline, without a sleep.
type timedOutSubquery struct{ entered bool }

func (r *timedOutSubquery) RunSubquery(ctx *ExecutionContext, stmt parser.Statement) (*Result, error) {
	r.entered = true
	<-ctx.Ctx.Done()
	return executeStatement(ctx, stmt)
}

func TestDMLSubqueriesTimeoutBeforePublish(t *testing.T) {
	s := setupSession(t)
	executeSQL(t, s, "CREATE TABLE items (id INT,v INT)")
	executeSQL(t, s, "INSERT INTO items VALUES (1,10),(2,20)")
	for _, sql := range []string{
		"UPDATE items SET v = (SELECT v FROM items LIMIT 1)",
		"UPDATE items SET v=99 WHERE id=(SELECT id FROM items LIMIT 1)",
		"DELETE FROM items WHERE id=(SELECT id FROM items LIMIT 1)",
	} {
		t.Run(sql, func(t *testing.T) {
			stmt, err := parser.Parse(sql)
			if err != nil {
				t.Fatal(err)
			}
			runner := new(timedOutSubquery)
			deadline, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			ctx := &ExecutionContext{Ctx: deadline, Storage: s.Storage(), Session: s, TxManager: s.TxManager, CreateCommand: CommandFactory, RunSubquery: runner}
			leave, err := s.TxManager.EnterStatement(deadline)
			if err != nil {
				t.Fatal(err)
			}
			_, err = executeStatement(ctx, stmt)
			leave()
			if !runner.entered || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("nested runner entered %v, err %v", runner.entered, err)
			}
			expectIsolationRows(t, s, "SELECT id,v FROM items ORDER BY id", [][]string{{"1", "10"}, {"2", "20"}})
		})
	}
}
