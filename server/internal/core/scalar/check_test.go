package scalar

import (
	"testing"
	"vaultdb/internal/core/parser"
)

func TestCheckPredicates(t *testing.T) {
	operand := func(expr parser.Expression) (interface{}, error) {
		switch n := expr.(type) {
		case parser.Value:
			return ParserValueToRaw(n), nil
		case *parser.Value:
			return ParserValueToRaw(*n), nil
		default:
			t.Fatalf("unexpected operand %T", n)
			return nil, nil
		}
	}
	for _, tc := range []struct {
		sql  string
		want bool
	}{
		{"9007199254740993 = 9007199254740992", false},
		{"9007199254740993 > 9007199254740992", true},
		{"2 IN (1, 2) AND NOT (4 BETWEEN 1 AND 3)", true},
		{"2 NOT IN (1, 2) OR 4 NOT BETWEEN 1 AND 4", false},
		{"NULL IS NULL", true},
		{"'' IS NOT NULL", true},
	} {
		t.Run(tc.sql, func(t *testing.T) {
			expr, err := parser.ParseCompleteExpression(tc.sql)
			if err != nil {
				t.Fatal(err)
			}
			got, err := Check(expr, operand)
			if err != nil || got != tc.want {
				t.Fatalf("got %t, %v, want %t", got, err, tc.want)
			}
		})
	}
}

func TestIncompleteIntervalReturnsError(t *testing.T) {
	if _, err := EvalArithmetic("2026-12-30", "INTERVAL", "+"); err == nil {
		t.Fatal("empty interval accepted")
	}
}
