package sel

import (
	"strings"

	"vaultdb/internal/core/executor/eval"
	"vaultdb/internal/core/executor/types"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
)

// Discard unrelated rows before a policy can reach a recursive branch.
// Only a built-in INT comparison against a literal can run before RLS.
// Never invoke user code. The policy and final SQL predicate still run for
// every remaining candidate, including rows of unexpected runtime types.
func rlsCandidates(rows []storage.Row, schema *storage.TableSchema, where parser.Expression) []storage.Row {
	if !parallelIntComparison(where, schema) {
		return rows
	}
	cmp := where.(*parser.BinaryExpr)
	col := cmp.Left.(*parser.ColumnRef)
	key := types.ParserValueToRaw(cmp.Right)
	for i, def := range schema.Columns {
		if !strings.EqualFold(def.Name, col.Name) {
			continue
		}
		var candidates []storage.Row
		for _, row := range rows {
			if i >= len(row) {
				return rows
			}
			_, integer := row[i].(int64)
			if integer || row[i] == nil {
				if match, err := eval.CompareValues(row[i], key, cmp.Operator); err == nil && !match {
					continue
				}
			}
			candidates = append(candidates, row)
		}
		return candidates
	}
	return rows
}
