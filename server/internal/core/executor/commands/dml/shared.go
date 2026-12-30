package dml

// Shared DML utilities: RETURNING projection, mutation notification,
// RLS enforcement, CHECK constraint enforcement.

import (
	"fmt"
	"strings"

	"vaultdb/internal/core/executor/types"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
)

var dmlIndexOperators = map[string]bool{
	"=":    true,
	"LIKE": true,
	"->":   true,
	"->>":  true,
}

func tryIndexLookup(ctx *types.ExecutionContext, dbName, tableName string, where parser.Expression) ([]int, bool) {
	var op string
	var left parser.Expression
	var right parser.Expression

	switch e := where.(type) {
	case *parser.BinaryExpr:
		if !dmlIndexOperators[e.Operator] {
			return nil, false
		}
		op = e.Operator
		left = e.Left
		right = e.Right
	case *parser.JSONAccess:
		if !dmlIndexOperators[e.Operator] {
			return nil, false
		}
		op = e.Operator
		left = e.Expr
		right = e.Argument
	default:
		return nil, false
	}

	col, ok := left.(*parser.ColumnRef)
	if !ok {
		return nil, false
	}

	// SQL ranges and composite predicates use the complete row predicate.
	switch op {
	case "LIKE":
		val := types.ValueToString(types.EvalOperandRaw(right))
		if val == "" || !strings.HasPrefix(val, "%") || !strings.HasSuffix(val, "%") {
			return nil, false
		}
		pattern := val[1 : len(val)-1]
		if pattern == "" {
			return nil, false
		}
		positions, ok := ctx.Storage.IndexFTSLookup(dbName, tableName, col.Name, pattern)
		if !ok || len(positions) == 0 {
			return nil, false
		}
		return positions, true
	default:
		queryVal := types.ValueToString(types.ParserValueToRaw(right))

		if queryVal == "" {
			return nil, false
		}

		positions, ok := ctx.Storage.IndexLookup(dbName, tableName, col.Name, queryVal)
		if !ok || len(positions) == 0 {
			return nil, false
		}
		return positions, true
	}
}

// readRowsForDML attempts index lookup when applicable or falls back to ReadCurrentRows.

// filterRowsAndPositionsWithRLS applies RLS USING policies to filter rows and their logical positions.

func executeReturningGeneric(rows []storage.Row, returningCols []parser.SelectColumn, schema *storage.TableSchema, ctx *types.ExecutionContext, oldRows ...storage.Row) (*types.Result, error) {
	resultRows := make([][]string, 0, len(rows))

	starMode := len(returningCols) == 0

	for i, row := range rows {
		// Set old/new row context for old.* / new.* syntax
		if ctx != nil {
			ctx.NewRow = row
			if i < len(oldRows) {
				ctx.OldRow = oldRows[i]
			} else {
				ctx.OldRow = row
			}
		}

		var projected []string
		if starMode {
			projected = make([]string, len(row))
			for i := range row {
				projected[i] = types.ValueToString(row[i])
			}
		} else {
			projected = make([]string, len(returningCols))
			for i, col := range returningCols {
				val, err := types.EvalOperand(col.Expr, row, schema, ctx)
				if err != nil {
					projected[i] = "ERR"
				} else {
					projected[i] = types.ValueToString(val)
				}
			}
		}
		resultRows = append(resultRows, projected)
	}

	var projectColumns []string
	if starMode {
		if schema != nil && len(schema.Columns) > 0 {
			projectColumns = make([]string, len(schema.Columns))
			for i, col := range schema.Columns {
				projectColumns[i] = col.Name
			}
		} else if len(resultRows) > 0 {
			projectColumns = make([]string, len(resultRows[0]))
			for i := range resultRows[0] {
				projectColumns[i] = fmt.Sprintf("col%d", i)
			}
		}
	} else {
		projectColumns = make([]string, len(returningCols))
		for i, col := range returningCols {
			if col.Alias != "" {
				projectColumns[i] = col.Alias
			} else if colRef, ok := col.Expr.(*parser.ColumnRef); ok {
				projectColumns[i] = colRef.Name
			} else {
				projectColumns[i] = fmt.Sprintf("col%d", i)
			}
		}
	}
	return &types.Result{
		Type:    "rows",
		Columns: projectColumns,
		Rows:    resultRows,
	}, nil
}

func notifyMutation(ctx *types.ExecutionContext, dbName, tableName string) {
	storage.AfterCommit(ctx.Storage, func() {
		if ctx.Stats != nil {
			ctx.Stats.InvalidateStats(dbName, tableName)
		}
		if ctx.Session != nil {
			ctx.Session.InvalidateResultCache(tableName)
		}
		if ctx.TxManager != nil {
			ctx.TxManager.BumpTableVersion(dbName, tableName)
		}
		types.NotifyBroadcaster(ctx, dbName, tableName)
	})
}

// enforceRLSPolicies checks if RLS is enabled and policies exist for the table.
func enforceRLSPolicies(ctx *types.ExecutionContext, dbName, tableName string) error {
	schema, err := ctx.Storage.GetTableSchema(dbName, tableName)
	if err != nil {
		return err
	}
	if !schema.RLSEnabled {
		return nil
	}
	if len(schema.Policies) == 0 {
		return fmt.Errorf("RLS is enabled on table '%s' but no policies are defined", tableName)
	}
	return nil
}

// COPY and MERGE construct rows without going through InsertCommand.
func validateImportedRows(ctx *types.ExecutionContext, db, table string, schema *storage.TableSchema, rows []storage.Row) error {
	if err := types.CheckRLSRows(ctx, db, table, schema, "INSERT", rows); err != nil {
		return err
	}
	for _, row := range rows {
		if err := enforceCheckConstraints(schema, row); err != nil {
			return err
		}
	}
	if err := types.EnforceForeignKeysOnInsert(ctx, db, table, rows); err != nil {
		return err
	}
	return enforceUniqueConstraints(db, table, schema, rows, ctx)
}

func enforceCheckConstraints(schema *storage.TableSchema, row storage.Row) error {
	for _, c := range schema.Constraints {
		if c.Type == "CHECK" && c.Expr != "" {
			ok, err := types.EvaluateCheckExpr(c.Expr, row, schema)
			if err != nil {
				return fmt.Errorf("CHECK constraint '%s': %w", c.Name, err)
			}
			if !ok {
				return fmt.Errorf("CHECK constraint '%s' violated", c.Name)
			}
		}
	}
	return nil
}

// enforceUniqueConstraints validates keys against the current write view.
func enforceUniqueConstraints(dbName, tableName string, schema *storage.TableSchema, rows []storage.Row, ctx *types.ExecutionContext) error {
	return enforceUniqueConstraintsReplacing(dbName, tableName, schema, nil, rows, ctx)
}

func enforceUniqueConstraintsReplacing(dbName, tableName string, schema *storage.TableSchema, replaced, rows []storage.Row, ctx *types.ExecutionContext) error {
	if len(rows) == 0 {
		return nil
	}
	type constraint struct {
		label string
		cols  []int
	}
	var constraints []constraint
	var primary []int
	for i, col := range schema.Columns {
		if col.PrimaryKey || col.NotNull {
			for _, row := range rows {
				if i >= len(row) || row[i] == nil {
					return fmt.Errorf("NOT NULL constraint failed for column '%s'", col.Name)
				}
			}
		}
		if col.Unique {
			constraints = append(constraints, constraint{"unique column " + col.Name, []int{i}})
		}
		if col.PrimaryKey {
			primary = append(primary, i)
		}
	}
	if len(primary) > 0 {
		constraints = append(constraints, constraint{"primary key", primary})
	}
	for _, spec := range schema.Constraints {
		if spec.Type == "UNIQUE" || spec.Type == "PRIMARY KEY" {
			cols, err := storage.UniqueColumnPositions(schema, spec.Columns)
			if err != nil {
				return err
			}
			constraints = append(constraints, constraint{"unique constraint " + spec.Name, cols})
		}
	}
	indexNames, err := ctx.Storage.ListIndexes(dbName, tableName)
	if err != nil {
		return err
	}
	for _, name := range indexNames {
		idx, ok := ctx.Storage.GetIndex(dbName, tableName, name)
		if !ok || !idx.IsUnique() {
			continue
		}
		cols := []int{idx.ColIndex()}
		if idx.Type() == "composite" {
			cols, err = storage.UniqueColumnPositions(schema, idx.Columns())
			if err != nil {
				return err
			}
		}
		constraints = append(constraints, constraint{"unique index " + name, cols})
	}
	if len(constraints) == 0 {
		return nil
	}
	current, err := ctx.Storage.ReadCurrentRows(dbName, tableName)
	if err != nil {
		return err
	}
	for _, spec := range constraints {
		if err := storage.ValidateUniqueRows(spec.label, spec.cols, current, replaced, rows); err != nil {
			return err
		}
	}
	return nil
}

// invalidatePlanCache invalidates the plan cache for a table if available.
func invalidatePlanCache(ctx *types.ExecutionContext, tableName string) {
	if ctx.Session != nil {
		ctx.Session.InvalidatePlanCache(tableName)
	}
}

// rowsEqual compares two rows element by element.
func rowsEqual(a, b storage.Row) bool {
	return types.RowsEqual(a, b)
}
