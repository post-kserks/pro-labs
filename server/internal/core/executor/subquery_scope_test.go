package executor

import (
	"fmt"
	"testing"
)

func TestSubqueryColumnScope(t *testing.T) {
	session := setupSession(t)
	seedHeroes(t, session)
	// Reverse the column order and use disjoint names. Row 2 deliberately
	// matches the outer id but fails the inner predicate.
	executeSQL(t, session, "CREATE TABLE allowed (name TEXT, id INT)")
	executeSQL(t, session, "INSERT INTO allowed VALUES ('élu', 1), ('hidden', 2)")
	for _, pred := range []string{
		"id IN (SELECT id FROM allowed WHERE name = 'élu')",
		"id IN (SELECT a.id FROM allowed a WHERE a.name = 'élu')",
		"EXISTS (SELECT 1 FROM allowed a WHERE a.id = h.id AND name = 'élu')",
		"id = (SELECT id FROM allowed WHERE name = 'élu')",
		"id = ANY (SELECT id FROM allowed WHERE name = 'élu')",
		"id = ALL (SELECT id FROM allowed WHERE name = 'élu')",
		"EXISTS (SELECT 1 FROM allowed a WHERE a.id = h.id AND level = 10)",
		"EXISTS (SELECT 1 FROM heroes x WHERE x.id = h.id AND x.id = 1)",
	} {
		t.Run(pred, func(t *testing.T) {
			sql := "SELECT id, name FROM heroes h WHERE " + pred
			if got := fmt.Sprint(executeSQL(t, session, sql).Rows); got != "[[1 Aragorn]]" {
				t.Fatalf("%s: %s", sql, got)
			}
		})
	}
}
