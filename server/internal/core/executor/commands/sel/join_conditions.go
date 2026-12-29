package sel

import (
	"fmt"
	"strings"

	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
)

func resolveJoinColumn(ref *parser.ColumnRef, schema *storage.TableSchema) (int, error) {
	name := ref.Name
	if ref.Table != "" {
		name = ref.Table + "." + name
	}
	for i, col := range schema.Columns {
		if strings.EqualFold(name, col.Name) {
			return i, nil
		}
		if ref.Table == "" && !strings.Contains(ref.Name, ".") {
			_, short, qualified := strings.Cut(col.Name, ".")
			if qualified && strings.EqualFold(name, short) {
				return i, nil
			}
		}
	}
	return -1, fmt.Errorf("column %q not found", name)
}

// Validate the ON scope even when one side has no rows. A subquery
// establishes a separate scope and is resolved by its own evaluator.
func validateJoinCondition(schema *storage.TableSchema, expressions ...parser.Expression) error {
	for _, expr := range expressions {
		var err error
		switch e := expr.(type) {
		case *parser.ColumnRef:
			_, err = resolveJoinColumn(e, schema)
		case *parser.BinaryExpr:
			err = validateJoinCondition(schema, e.Left, e.Right)
		case *parser.AndExpr:
			err = validateJoinCondition(schema, e.Left, e.Right)
		case *parser.OrExpr:
			err = validateJoinCondition(schema, e.Left, e.Right)
		case *parser.NotExpr:
			err = validateJoinCondition(schema, e.Expr)
		case *parser.InExpr:
			if err = validateJoinCondition(schema, e.Left); err == nil {
				err = validateJoinCondition(schema, e.Right...)
			}
		case *parser.BetweenExpr:
			err = validateJoinCondition(schema, e.Expr, e.Lower, e.Upper)
		case *parser.FunctionCall:
			err = validateJoinCondition(schema, e.Args...)
		case *parser.CastExpr:
			err = validateJoinCondition(schema, e.Expr)
		case *parser.CaseExpr:
			err = validateJoinCondition(schema, e.Base, e.Else)
			for _, branch := range e.Whens {
				if err != nil {
					break
				}
				err = validateJoinCondition(schema, branch.Condition, branch.Result)
			}
		case *parser.JsonPathExpr:
			err = validateJoinCondition(schema, e.Left)
		case *parser.JSONAccess:
			err = validateJoinCondition(schema, e.Expr, e.Argument)
		case *parser.ComparisonSubqueryExpr:
			err = validateJoinCondition(schema, e.Left)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// An equijoin can use raw hash keys if both evaluated columns have the
// same supported runtime type. Mixed types require the evaluator.
func tryHashEquiJoin(joinType string, cond parser.Expression, schema *storage.TableSchema, leftWidth int, left, right []storage.Row) ([]storage.Row, bool) {
	switch joinType {
	case "INNER", "", "LEFT", "RIGHT":
	default:
		return nil, false
	}
	bin, ok := cond.(*parser.BinaryExpr)
	if !ok || bin.Operator != "=" {
		return nil, false
	}
	leftRef, ok := bin.Left.(*parser.ColumnRef)
	if !ok {
		return nil, false
	}
	rightRef, ok := bin.Right.(*parser.ColumnRef)
	if !ok {
		return nil, false
	}
	leftCol, leftErr := resolveJoinColumn(leftRef, schema)
	rightCol, rightErr := resolveJoinColumn(rightRef, schema)
	if leftErr != nil || rightErr != nil {
		return nil, false
	}
	if leftCol >= leftWidth {
		leftCol, rightCol = rightCol, leftCol
	}
	if leftCol >= leftWidth || rightCol < leftWidth {
		return nil, false
	}
	rightCol -= leftWidth

	probe, build := left, right
	probeCol, buildCol := leftCol, rightCol
	buildWidth := len(schema.Columns) - leftWidth
	if joinType == "RIGHT" {
		probe, build = right, left
		probeCol, buildCol = rightCol, leftCol
		buildWidth = leftWidth
	}
	var keyType string
	buckets := make(map[storage.Value][]int, len(build))
	for i, row := range build {
		if buildCol >= len(row) {
			return nil, false
		}
		value := row[buildCol]
		if !checkHashJoinKey(value, &keyType) {
			return nil, false
		}
		if value != nil {
			buckets[value] = append(buckets[value], i)
		}
	}
	joined := make([]storage.Row, 0)
	nulls := make(storage.Row, buildWidth)
	for _, row := range probe {
		if probeCol >= len(row) {
			return nil, false
		}
		value := row[probeCol]
		if !checkHashJoinKey(value, &keyType) {
			return nil, false
		}
		matches := buckets[value]
		if len(matches) == 0 && (joinType == "LEFT" || joinType == "RIGHT") {
			joined = append(joined, joinPair(row, nulls, joinType == "RIGHT"))
		}
		for _, j := range matches {
			joined = append(joined, joinPair(row, build[j], joinType == "RIGHT"))
		}
	}
	return joined, true
}

func checkHashJoinKey(value storage.Value, keyType *string) bool {
	var kind string
	switch value.(type) {
	case nil:
		return true
	case int64:
		kind = "int64"
	case string:
		kind = "string"
	case bool:
		kind = "bool"
	default:
		return false
	}
	if *keyType == "" {
		*keyType = kind
	}
	return *keyType == kind
}

func joinPair(probe, build storage.Row, swap bool) storage.Row {
	if swap {
		probe, build = build, probe
	}
	row := make(storage.Row, len(probe)+len(build))
	copy(row, probe)
	copy(row[len(probe):], build)
	return row
}
