package ddl

import (
	"fmt"
	"strings"

	"vaultdb/internal/core/executor/types"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
)

func validateAddedCheck(check storage.TableConstraint, schema *storage.TableSchema, rows []storage.Row) error {
	expr, err := parser.ParseCompleteExpression(check.Expr)
	if err != nil {
		return fmt.Errorf("CHECK constraint %q: %w", check.Name, err)
	}
	if err := validateCheckExpression(expr, schema, true); err != nil {
		return fmt.Errorf("CHECK constraint %q: %w", check.Name, err)
	}
	for i, row := range rows {
		valid, err := types.EvaluateCheckExpr(check.Expr, row, schema)
		if err != nil {
			return fmt.Errorf("CHECK constraint %q on row %d: %w", check.Name, i+1, err)
		}
		if !valid {
			return fmt.Errorf("CHECK constraint %q violated by row %d", check.Name, i+1)
		}
	}
	return nil
}

// Validate even when the table is empty. Limit the expression to forms
// understood by the row-local CHECK evaluator.
func validateCheckExpression(expr parser.Expression, schema *storage.TableSchema, predicate bool) error {
	var operands []parser.Expression
	isPredicate := false
	switch node := expr.(type) {
	case *parser.BinaryExpr:
		switch node.Operator {
		case "=", "!=", "<", ">", "<=", ">=", "IS", "IS NOT":
			isPredicate = true
		case "+", "-", "*", "/":
		default:
			return fmt.Errorf("unsupported CHECK operator %q", node.Operator)
		}
		operands = []parser.Expression{node.Left, node.Right}
	case *parser.AndExpr:
		return validateCheckPredicates(schema, node.Left, node.Right)
	case *parser.OrExpr:
		return validateCheckPredicates(schema, node.Left, node.Right)
	case *parser.NotExpr:
		return validateCheckPredicates(schema, node.Expr)
	case *parser.InExpr:
		isPredicate = true
		operands = append([]parser.Expression{node.Left}, node.Right...)
	case *parser.BetweenExpr:
		isPredicate = true
		operands = []parser.Expression{node.Expr, node.Lower, node.Upper}
	case *parser.ColumnRef:
		if node.Table != "" && !strings.EqualFold(node.Table, schema.Name) {
			return fmt.Errorf("invalid table qualifier %q", node.Table)
		}
		if _, err := storage.UniqueColumnPositions(schema, []string{node.Name}); err != nil {
			return err
		}
	case parser.Value, *parser.Value:
	default:
		return fmt.Errorf("unsupported CHECK expression %T", expr)
	}
	if predicate && !isPredicate {
		return fmt.Errorf("CHECK expression must be a predicate")
	}
	for _, operand := range operands {
		if err := validateCheckExpression(operand, schema, false); err != nil {
			return err
		}
	}
	return nil
}

func validateCheckPredicates(schema *storage.TableSchema, predicates ...parser.Expression) error {
	for _, predicate := range predicates {
		if err := validateCheckExpression(predicate, schema, true); err != nil {
			return err
		}
	}
	return nil
}
