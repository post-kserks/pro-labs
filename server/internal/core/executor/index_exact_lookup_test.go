package executor

import (
	"fmt"
	"reflect"
	"testing"

	"vaultdb/internal/core/index"
	"vaultdb/internal/core/storage"
)

func TestExactIndexLookupUsesCompleteKeys(t *testing.T) {
	session := setupSession(t)
	executeSQL(t, session, "CREATE TABLE items (id INT, label TEXT)")
	executeSQL(t, session, "INSERT INTO items VALUES (10,'many'),(20,'many'),(20,'one'),(200,'many'),(NULL,'many')")
	executeSQL(t, session, "CREATE INDEX items_id ON items(id)")
	executeSQL(t, session, "CREATE INDEX items_label ON items(label)")

	check := func(where, want string, scanned int) {
		t.Helper()
		indexed := executeSQL(t, session, "SELECT id, label FROM items "+where)
		if got := fmt.Sprint(indexed.Rows); got != want || indexed.RowsScanned != scanned {
			t.Errorf("%s returned %s over %d candidates, want %s over %d", where, got, indexed.RowsScanned, want, scanned)
		}
	}
	for range 2 {
		check("WHERE id = 999", "[]", 0)
	}
	check("WHERE id = 20 ORDER BY label", "[[20 many] [20 one]]", 2)
	check("WHERE id = 20 AND label = 'one'", "[[20 one]]", 1)
	check("WHERE label = 'one' AND id = 20", "[[20 one]]", 1)
	check("WHERE id = 999 AND label = 'many'", "[]", 0)
	check("WHERE label = 'many' AND id = 999", "[]", 0)
	check("WHERE label = 'one' AND id = 10", "[]", 1)
	check("WHERE id = 20.0 ORDER BY label", "[[20 many] [20 one]]", 5)
	check("WHERE id = '20' ORDER BY label", "[[20 many] [20 one]]", 5)
	executeSQLExpectError(t, session, "SELECT id FROM items WHERE id = 999 AND id = 'broken'")
	executeSQLExpectError(t, session, "SELECT id FROM items WHERE id = 'broken' AND id = 999")
	check("WHERE id = 20 FOR UPDATE", "[[20 many] [20 one]]", 2)

	executeSQL(t, session, "CREATE TABLE composite_items (id INT, tag TEXT)")
	executeSQL(t, session, "INSERT INTO composite_items VALUES (20,'one')")
	executeSQL(t, session, "CREATE INDEX composite_items_idx ON composite_items(id, tag)")
	result := executeSQL(t, session, "SELECT id FROM composite_items WHERE id = 20")
	if !reflect.DeepEqual(result.Rows, [][]string{{"20"}}) || result.RowsScanned != 1 {
		t.Fatalf("partial composite key returned %v over %d candidates", result.Rows, result.RowsScanned)
	}

	engine := session.executor.storage.PageEngine()
	historical := engine.CurrentTxID()
	executeSQL(t, session, "BEGIN")
	executeSQL(t, session, "INSERT INTO items VALUES (777,'pending')")
	check("WHERE id = 777", "[[777 pending]]", 6)
	executeSQL(t, session, "ROLLBACK")
	check("WHERE id = 777", "[]", 0)
	executeSQL(t, session, "INSERT INTO items VALUES (777,'committed')")
	check("WHERE id = 777", "[[777 committed]]", 1)
	check(fmt.Sprintf("VERSION %d WHERE id = 777", historical), "[]", 5)
	withCommitted := engine.CurrentTxID()
	executeSQL(t, session, "UPDATE items SET id = 778 WHERE id = 777")
	check("WHERE id = 777", "[]", 0)
	check("WHERE id = 778", "[[778 committed]]", 1)
	check(fmt.Sprintf("VERSION %d WHERE id = 777", withCommitted), "[[777 committed]]", 6)

	incomplete, ok := engine.GetIndex("mydb", "items", "items_id")
	if !ok {
		t.Fatal("index missing")
	}
	incomplete.(*index.BTreeIndex).Delete(1)
	check("WHERE id = 20 ORDER BY label", "[[20 many] [20 one]]", 6)

	executeSQL(t, session, "DROP INDEX items_id")
	executeSQL(t, session, "CREATE INDEX items_id ON items(id)")
	if _, err := engine.InsertRows("mydb", "items", []storage.Row{{float64(1000000), "normalized"}}); err != nil {
		t.Fatal(err)
	}
	check("WHERE id = 1000000", "[[1000000 normalized]]", 1)
	executeSQL(t, session, "DELETE FROM items WHERE id = 1000000")
	check("WHERE id = 1000000", "[]", 0)
}
