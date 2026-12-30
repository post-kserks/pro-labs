package storage

import (
	"fmt"
	"os"
	"strings"

	"vaultdb/internal/core/parser"
)

// Validate definitions against the catalog after schema replay and discovery.
// Legacy CHECK expressions use the row-local evaluator, including its
// function and cast operands, so the rules for new DDL are more restrictive.
func (e *PageStorageEngine) validateRecoveredConstraints() error {
	for key, table := range e.tables {
		schema := table.schema
		for _, constraint := range schema.Constraints {
			var err error
			switch constraint.Type {
			case "CHECK":
				var expr parser.Expression
				expr, err = parser.ParseCompleteExpression(constraint.Expr)
				if err == nil {
					err = bindRecoveredCheck(expr, schema, true)
				}
			case "FOREIGN_KEY":
				err = e.validateRecoveredForeignKey(constraint, schema)
			}
			if err != nil {
				return fmt.Errorf("%s constraint %q on %s: %w", constraint.Type, constraint.Name, key, err)
			}
		}
	}
	return nil
}

func (e *PageStorageEngine) validateRecoveredForeignKey(fk TableConstraint, child *TableSchema) error {
	if len(fk.Columns) == 0 || len(fk.Columns) != len(fk.RefCols) {
		return fmt.Errorf("incompatible column lists")
	}
	childPositions, err := UniqueColumnPositions(child, fk.Columns)
	if err != nil {
		return err
	}
	if err := validateObjectName(fk.RefTable); err != nil {
		return err
	}
	parent, err := e.recoveredParent(child.Database, fk.RefTable)
	if err != nil {
		return err
	}
	parentPositions, err := UniqueColumnPositions(parent.schema, fk.RefCols)
	if err != nil {
		return err
	}
	for i, childPosition := range childPositions {
		childCol, parentCol := child.Columns[childPosition], parent.schema.Columns[parentPositions[i]]
		if !strings.EqualFold(childCol.Type, parentCol.Type) {
			return fmt.Errorf("incompatible column types for %q and %q", childCol.Name, parentCol.Name)
		}
	}
	return nil
}

func bindRecoveredCheck(expr parser.Expression, schema *TableSchema, predicate bool) error {
	var operands []parser.Expression
	switch node := expr.(type) {
	case *parser.BinaryExpr:
		if predicate {
			switch node.Operator {
			case "+", "-", "*", "/":
				return fmt.Errorf("CHECK expression must be a predicate")
			}
		}
		operands = []parser.Expression{node.Left, node.Right}
	case *parser.AndExpr:
		return bindRecoveredCheckOperands(schema, predicate, node.Left, node.Right)
	case *parser.OrExpr:
		return bindRecoveredCheckOperands(schema, predicate, node.Left, node.Right)
	case *parser.NotExpr:
		return bindRecoveredCheck(node.Expr, schema, predicate)
	case *parser.InExpr:
		operands = append([]parser.Expression{node.Left}, node.Right...)
	case *parser.BetweenExpr:
		operands = []parser.Expression{node.Expr, node.Lower, node.Upper}
	case *parser.FunctionCall:
		operands = node.Args
	default:
		if predicate {
			return fmt.Errorf("CHECK expression must be a predicate, got %T", expr)
		}
		return bindRecoveredCheckValue(expr, schema)
	}
	return bindRecoveredCheckOperands(schema, false, operands...)
}

func bindRecoveredCheckOperands(schema *TableSchema, predicate bool, operands ...parser.Expression) error {
	for _, operand := range operands {
		if err := bindRecoveredCheck(operand, schema, predicate); err != nil {
			return err
		}
	}
	return nil
}

func bindRecoveredCheckValue(expr parser.Expression, schema *TableSchema) error {
	switch node := expr.(type) {
	case nil, parser.Value, *parser.Value:
		return nil
	case *parser.ColumnRef:
		// The legacy evaluator falls back to the local name when a
		// qualifier no longer matches, for example after table rename.
		_, err := UniqueColumnPositions(schema, []string{node.Name})
		return err
	case *parser.CastExpr:
		return bindRecoveredCheck(node.Expr, schema, false)
	case *parser.CaseExpr:
		if err := bindRecoveredCheckOperands(schema, false, node.Base, node.Else); err != nil {
			return err
		}
		for _, arm := range node.Whens {
			if err := bindRecoveredCheckOperands(schema, false, arm.Condition, arm.Result); err != nil {
				return err
			}
		}
		return nil
	case *parser.JsonPathExpr:
		return bindRecoveredCheck(node.Left, schema, false)
	case *parser.JSONAccess:
		return bindRecoveredCheckOperands(schema, false, node.Expr, node.Argument)
	default:
		return fmt.Errorf("unsupported CHECK operand %T", expr)
	}
}

// Resolve a case alias to the already discovered heap, never a temporary
// handle that could be closed while its pages are still in the buffer pool.
func (e *PageStorageEngine) recoveredParent(db, name string) (*pageTable, error) {
	if parent := e.tables[db+"/"+name]; parent != nil {
		return parent, nil
	}
	target, err := os.Stat(e.tablePath(db, name))
	if err != nil {
		return nil, fmt.Errorf("referenced table %q: %w", name, err)
	}
	for _, t := range e.tables {
		if t.schema.Database != db {
			continue
		}
		info, err := os.Stat(e.tablePath(db, t.schema.Name))
		if err != nil {
			return nil, err
		}
		if os.SameFile(target, info) {
			return t, nil
		}
	}
	return nil, fmt.Errorf("referenced table %q not discovered", name)
}
