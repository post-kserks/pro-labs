package storage

import (
	"fmt"
	"strconv"
	"strings"

	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/scalar"
	"vaultdb/internal/core/storage/page"
)

// ForeignKeyRowKey preserves the DML key encoding, including MATCH SIMPLE
// (a NULL component exempts the entire child key).
func ForeignKeyRowKey(row Row, positions []int) string {
	var b strings.Builder
	for _, i := range positions {
		if i < 0 || i >= len(row) || row[i] == nil {
			return ""
		}
		value := scalar.ValueToString(row[i])
		b.WriteString(strconv.Itoa(len(value)))
		b.WriteByte(':')
		b.WriteString(value)
	}
	return b.String()
}

// Recovery runs under the exclusive checkpoint barrier. Use the same visibility
// rule as ReadCurrentRows, without retaining whole tables or historical rows.
func (e *PageStorageEngine) visitRecoveredRows(t *pageTable, visit func(Row) error) error {
	boundary := e.txCounter.Load()
	return e.scanTuplesRaw(t, func(_ page.PageID, _ *page.Page, _ uint16, created, deleted uint64, raw []byte) (bool, error) {
		if !e.visibleAt(created, deleted, boundary) {
			return false, nil
		}
		_, _, row, err := DecodeRow(raw, t.schema)
		if err != nil {
			return false, err
		}
		return false, visit(row)
	})
}

// Run only after undo and invalidation of pre-replay buffers, before publishing
// the checkpoint or retiring any fallback. Self-references use the final view.
func (e *PageStorageEngine) validateRecoveredRows() error {
	for key, t := range e.tables {
		var checks []func(Row) error
		for _, c := range t.schema.Constraints {
			switch c.Type {
			case "CHECK":
				expr, err := parser.ParseCompleteExpression(c.Expr)
				if err != nil {
					return fmt.Errorf("CHECK %q on %s: %w", c.Name, key, err)
				}
				resolver := recoveredCheck{schema: t.schema}
				checks = append(checks, func(row Row) error {
					resolver.row = row
					ok, err := scalar.Check(expr, resolver.operand)
					if err != nil {
						return fmt.Errorf("CHECK %q: %w", c.Name, err)
					}
					if !ok {
						return fmt.Errorf("CHECK %q violated", c.Name)
					}
					return nil
				})
			case "FOREIGN_KEY":
				if err := e.validateRecoveredReferences(t, c); err != nil {
					return fmt.Errorf("FOREIGN KEY %q on %s: %w", c.Name, key, err)
				}
			}
		}
		if len(checks) == 0 {
			continue
		}
		err := e.visitRecoveredRows(t, func(row Row) error {
			for _, check := range checks {
				if err := check(row); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("validate rows of %s: %w", key, err)
		}
	}
	return nil
}

func (e *PageStorageEngine) validateRecoveredReferences(child *pageTable, fk TableConstraint) error {
	parent, err := e.recoveredParent(child.schema.Database, fk.RefTable)
	if err != nil {
		return err
	}
	ref, err := UniqueColumnPositions(parent.schema, fk.RefCols)
	if err != nil {
		return err
	}
	cols, err := UniqueColumnPositions(child.schema, fk.Columns)
	if err != nil {
		return err
	}
	keys := make(map[string]struct{})
	if err := e.visitRecoveredRows(parent, func(row Row) error {
		if key := ForeignKeyRowKey(row, ref); key != "" {
			keys[key] = struct{}{}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("read %s: %w", fk.RefTable, err)
	}
	return e.visitRecoveredRows(child, func(row Row) error {
		key := ForeignKeyRowKey(row, cols)
		if _, ok := keys[key]; key != "" && !ok {
			return fmt.Errorf("violated, missing reference in %q", fk.RefTable)
		}
		return nil
	})
}

type recoveredCheck struct {
	schema *TableSchema
	row    Row
}

// Only deterministic row-local expressions are safe during startup. Never
// dispatch an arbitrary persisted function through the SQL function registry.
func (r *recoveredCheck) operand(expr parser.Expression) (interface{}, error) {
	switch n := expr.(type) {
	case nil:
		return nil, nil
	case parser.Value:
		return scalar.ParserValueToRaw(n), nil
	case *parser.Value:
		return scalar.ParserValueToRaw(*n), nil
	case *parser.ColumnRef:
		for i, col := range r.schema.Columns {
			if strings.EqualFold(col.Name, n.Name) && i < len(r.row) {
				return r.row[i], nil
			}
		}
		return nil, fmt.Errorf("missing column %q", n.Name)
	case *parser.BinaryExpr:
		switch n.Operator {
		case "+", "-", "*", "/":
			left, err := r.operand(n.Left)
			if err != nil {
				return nil, err
			}
			right, err := r.operand(n.Right)
			if err != nil {
				return nil, err
			}
			return scalar.EvalArithmetic(left, right, n.Operator)
		}
		return scalar.CheckOperand(n, r.operand)
	case *parser.AndExpr, *parser.OrExpr, *parser.NotExpr, *parser.InExpr, *parser.BetweenExpr:
		return scalar.CheckOperand(n, r.operand)
	case *parser.CastExpr:
		value, err := r.operand(n.Expr)
		if err != nil {
			return nil, err
		}
		return scalar.Cast(value, n.TargetType)
	case *parser.FunctionCall:
		name := strings.ToUpper(n.Name)
		if (name != "ABS" && name != "LEN" && name != "LENGTH") || len(n.Args) != 1 {
			return nil, fmt.Errorf("unsupported recovery function %q", n.Name)
		}
		arg, err := r.operand(n.Args[0])
		if err != nil {
			return nil, err
		}
		if name != "ABS" {
			return scalar.Length([]interface{}{arg})
		}
		return scalar.FnAbs([]interface{}{arg}, nil)
	default:
		return nil, fmt.Errorf("unsupported recovery operand %T", expr)
	}
}
