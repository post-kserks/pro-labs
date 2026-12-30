package executor

import "testing"

func TestBindParameterCountUsesSQLTokens(t *testing.T) {
	for _, tc := range []struct {
		sql  string
		want int
	}{
		{sql: "SELECT 1", want: 0},
		{sql: "SELECT '$100', $$ $102 $$", want: 0},
		{sql: "UPDATE items SET label = COALESCE($2, (SELECT CAST($4 AS TEXT)))", want: 4},
		{sql: "DELETE FROM items WHERE id IN ($1, $3)", want: 3},
		{sql: "SELECT * FROM items WHERE id BETWEEN $5 AND $6", want: 6},
		{sql: "SELECT $8, $3, $8, '$200'", want: 8},
	} {
		if got := BindParameterCount(tc.sql); got != tc.want {
			t.Errorf("%s: parameter count %d, want %d", tc.sql, got, tc.want)
		}
	}
}
