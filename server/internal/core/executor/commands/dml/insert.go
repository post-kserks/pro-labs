package dml

// INSERT command implementation.

import (
	"fmt"
	"strconv"
	"strings"

	"vaultdb/internal/core/executor/types"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
)

type InsertCommand struct {
	stmt *parser.InsertStatement
}

// SetStmt sets the statement for this command. Used by the root executor's commit-apply path.
func (c *InsertCommand) SetStmt(stmt *parser.InsertStatement) { c.stmt = stmt }

func init() {
	types.RegisterCommand("INSERT", func(stmt parser.Statement) types.Command {
		return &InsertCommand{stmt: stmt.(*parser.InsertStatement)}
	})
}

func (c *InsertCommand) Execute(ctx *types.ExecutionContext) (*types.Result, error) {
	dbName, _ := types.RequireCurrentDB(ctx)
	if dbName != "" {
		if err := enforceRLSPolicies(ctx, dbName, c.stmt.TableName); err != nil {
			return nil, err
		}
	}
	activeTx := ctx.Session.GetActiveTx()
	if !ctx.InCommitApply && activeTx != nil && activeTx.State == txmanager.TxActive {
		schema, err := ctx.Storage.GetTableSchema(dbName, c.stmt.TableName)
		if err != nil {
			return nil, err
		}
		if (c.stmt.OnConflict != nil || c.stmt.OrReplace) && schema.PartitionBy != nil {
			return nil, fmt.Errorf("transactional UPSERT on a partitioned table is unsupported")
		}
		frozen, err := types.FreezeInsert(c.stmt, ctx)
		if err != nil {
			return nil, err
		}
		if schema.RLSEnabled {
			var base []storage.Row
			if frozen.OrReplace || frozen.OnConflict != nil {
				base, err = ctx.ReadVisibleRows(dbName, c.stmt.TableName)
				if err != nil {
					return nil, err
				}
			}
			probe := InsertCommand{stmt: frozen}
			if _, err := probe.OverlayRows(ctx, schema, base); err != nil {
				return nil, err
			}
		}
		ctx.TxManager.AddOp(activeTx, txmanager.PendingOp{
			Type:    "insert",
			DB:      ctx.Session.CurrentDatabase(),
			Table:   c.stmt.TableName,
			Payload: frozen,
		})
		// For a plain VALUES statement, every row was accepted into the
		// transaction. Conflict handling can only determine affected rows
		// at apply time, so don't report the submitted count for UPSERT.
		affected := 0
		if c.stmt.SelectQuery == nil && c.stmt.OnConflict == nil && !c.stmt.OrReplace {
			affected = len(frozen.Rows)
		}
		return &types.Result{
			Type:     "message",
			Message:  fmt.Sprintf("Buffered INSERT (tx %d). Not committed yet.", ctx.Session.GetActiveTx().ID),
			Affected: affected,
		}, nil
	}
	return c.ExecuteImmediate(ctx)
}

// PrepareSchema applies schema-free column inference before entering the
// atomic row-write scope. The SQL publication lock covers both steps.
func (c *InsertCommand) PrepareSchema(ctx *types.ExecutionContext) (bool, error) {
	if len(c.stmt.Rows) == 0 {
		return false, nil
	}
	dbName, err := types.RequireCurrentDB(ctx)
	if err != nil {
		return false, err
	}
	schema, err := ctx.Storage.GetTableSchema(dbName, c.stmt.TableName)
	if err != nil {
		return false, err
	}
	if len(schema.Columns) != 0 {
		return false, nil
	}

	inferred := make([]storage.ColumnSchema, len(c.stmt.Rows[0]))
	for i, expr := range c.stmt.Rows[0] {
		val, err := types.EvalOperand(expr, nil, nil, ctx)
		if err != nil {
			return false, err
		}
		name := fmt.Sprintf("col%d", i)
		if len(c.stmt.Columns) > i {
			name = c.stmt.Columns[i]
		}
		inferred[i] = storage.ColumnSchema{Name: name, Type: types.InferType(val)}
	}
	for i, col := range inferred {
		if err := ctx.Storage.AlterTableAddColumn(dbName, c.stmt.TableName, col, nil); err != nil {
			return i > 0, fmt.Errorf("infer schema failed: %w", err)
		}
	}
	return len(inferred) > 0, nil
}

// ExecuteImmediate applies the INSERT immediately (skips tx buffering).
// Used by the commit-apply path in the root executor.
func (c *InsertCommand) ExecuteImmediate(ctx *types.ExecutionContext) (*types.Result, error) {
	dbName, err := types.RequireCurrentDB(ctx)
	if err != nil {
		return c.executeImmediateInner(ctx)
	}
	var result *types.Result
	err = types.MutateUnderTableLock(ctx, dbName, c.stmt.TableName, func() error {
		var e error
		result, e = c.executeImmediateInner(ctx)
		return e
	})
	return result, err
}

func (c *InsertCommand) executeImmediateInner(ctx *types.ExecutionContext) (*types.Result, error) {
	if ctx.Ctx != nil {
		select {
		case <-ctx.Ctx.Done():
			return nil, fmt.Errorf("query timeout: %w", ctx.Ctx.Err())
		default:
		}
	}

	dbName, err := types.RequireCurrentDB(ctx)
	if err != nil {
		return nil, err
	}

	if !ctx.Storage.TableExists(dbName, c.stmt.TableName) {
		return nil, fmt.Errorf("table '%s' does not exist", c.stmt.TableName)
	}

	// Keep the cached statement immutable when translating INSERT OR REPLACE.
	if c.stmt.OrReplace && c.stmt.OnConflict == nil {
		stmt := *c.stmt
		stmt.OnConflict = &parser.OnConflictClause{Action: "UPDATE"}
		c = &InsertCommand{stmt: &stmt}
	}

	schema, err := ctx.Storage.GetTableSchema(dbName, c.stmt.TableName)
	if err != nil {
		return nil, err
	}

	if c.stmt.SelectQuery != nil {
		return c.executeInsertSelect(ctx, dbName, schema)
	}

	if len(schema.Columns) == 0 && len(c.stmt.Rows) > 0 {
		return nil, fmt.Errorf("cannot infer schema for table '%s' during transaction apply", c.stmt.TableName)
	}

	rowsToInsert, err := c.BuildRows(schema, ctx)
	if err != nil {
		return nil, err
	}

	if err := types.FillAutoIncrementColumns(ctx, dbName, c.stmt.TableName, schema, rowsToInsert); err != nil {
		return nil, err
	}

	for i, row := range rowsToInsert {
		for j, col := range schema.Columns {
			if col.NotNull && j < len(row) && row[j] == nil {
				return nil, fmt.Errorf("NOT NULL constraint failed for column '%s'", col.Name)
			}
			if col.Type == "ENUM" && len(col.EnumValues) > 0 && j < len(row) && row[j] != nil {
				val := types.ValueToString(row[j])
				valid := false
				for _, ev := range col.EnumValues {
					if val == ev {
						valid = true
						break
					}
				}
				if !valid {
					return nil, fmt.Errorf("invalid ENUM value '%s' for column '%s' (valid: %v)", val, col.Name, col.EnumValues)
				}
			}
		}
		_ = i
	}

	for i, row := range rowsToInsert {
		if err := enforceCheckConstraints(schema, row); err != nil {
			return nil, fmt.Errorf("row %d: %w", i, err)
		}
	}

	if err := types.CheckRLSRows(ctx, dbName, c.stmt.TableName, schema, "INSERT", rowsToInsert); err != nil {
		return nil, err
	}
	if c.stmt.OnConflict != nil {
		return c.executeUpsert(ctx, dbName, schema, rowsToInsert)
	}

	if err := types.EnforceForeignKeysOnInsert(ctx, dbName, c.stmt.TableName, rowsToInsert); err != nil {
		return nil, err
	}
	if err := enforceUniqueConstraints(dbName, c.stmt.TableName, schema, rowsToInsert, ctx); err != nil {
		return nil, err
	}

	// Route to partition if table is partitioned
	if schema.PartitionBy != nil {
		return c.executePartitionedInsert(ctx, dbName, schema, rowsToInsert)
	}

	affected, err := ctx.Storage.InsertRows(dbName, c.stmt.TableName, rowsToInsert)
	if err != nil {
		return nil, err
	}

	notifyMutation(ctx, dbName, c.stmt.TableName)
	invalidatePlanCache(ctx, c.stmt.TableName)
	types.FireTriggers(ctx, dbName, c.stmt.TableName, "INSERT")

	if c.stmt.Returning != nil {
		return c.executeReturning(ctx, dbName, schema, rowsToInsert)
	}

	return &types.Result{Type: "affected", Affected: affected}, nil
}

// BuildRows constructs the storage rows from the INSERT statement's value lists.
func (c *InsertCommand) BuildRows(schema *storage.TableSchema, ctx *types.ExecutionContext) ([]storage.Row, error) {
	result := make([]storage.Row, 0, len(c.stmt.Rows))

	if len(c.stmt.Columns) == 0 {
		for rowIndex, row := range c.stmt.Rows {
			if len(row) != len(schema.Columns) {
				return nil, fmt.Errorf("insert row %d has %d values, expected %d", rowIndex, len(row), len(schema.Columns))
			}
			normalized := make(storage.Row, len(row))
			for i, expr := range row {
				val, err := types.EvalOperand(expr, nil, nil, ctx)
				if err != nil {
					return nil, fmt.Errorf("column '%s': %w", schema.Columns[i].Name, err)
				}
				converted, err := types.NormalizeForColumn(val, schema.Columns[i])
				if err != nil {
					return nil, fmt.Errorf("column '%s': %w", schema.Columns[i].Name, err)
				}
				normalized[i] = converted
			}
			if err := applyComputedColumns(normalized, schema, ctx); err != nil {
				return nil, err
			}
			result = append(result, normalized)
		}
		return result, nil
	}

	columnIndex := make(map[string]int, len(schema.Columns))
	for idx, col := range schema.Columns {
		columnIndex[strings.ToLower(col.Name)] = idx
	}

	mappedColumns := make([]int, len(c.stmt.Columns))
	for i, name := range c.stmt.Columns {
		idx, ok := columnIndex[strings.ToLower(name)]
		if !ok {
			return nil, fmt.Errorf("unknown column '%s'", name)
		}
		mappedColumns[i] = idx
	}

	specifiedCols := make(map[int]bool, len(mappedColumns))
	for _, idx := range mappedColumns {
		specifiedCols[idx] = true
	}

	for rowIndex, row := range c.stmt.Rows {
		if len(row) != len(mappedColumns) {
			return nil, fmt.Errorf("insert row %d has %d values, expected %d", rowIndex, len(row), len(mappedColumns))
		}

		normalized := make(storage.Row, len(schema.Columns))
		for i := range normalized {
			normalized[i] = nil
		}

		for i, expr := range row {
			colIdx := mappedColumns[i]
			val, err := types.EvalOperand(expr, nil, nil, ctx)
			if err != nil {
				return nil, fmt.Errorf("column '%s': %w", schema.Columns[colIdx].Name, err)
			}
			converted, err := types.NormalizeForColumn(val, schema.Columns[colIdx])
			if err != nil {
				return nil, fmt.Errorf("column '%s': %w", schema.Columns[colIdx].Name, err)
			}
			normalized[colIdx] = converted
		}
		applyDefaults(normalized, schema, specifiedCols)
		if err := applyComputedColumns(normalized, schema, ctx); err != nil {
			return nil, err
		}
		result = append(result, normalized)
	}

	return result, nil
}

func (c *InsertCommand) executeUpsert(ctx *types.ExecutionContext, dbName string, schema *storage.TableSchema, rowsToInsert []storage.Row) (*types.Result, error) {
	table := c.stmt.TableName
	existingRows, err := ctx.Storage.ReadCurrentRows(dbName, table)
	if err != nil {
		return nil, err
	}
	type upsertMutation struct {
		oldRow, newRow storage.Row
		matches        func(storage.Row) bool
	}
	var mutations []upsertMutation
	finalRows, err := applyUpsert(ctx, c.stmt.OnConflict, schema, append([]storage.Row(nil), existingRows...), rowsToInsert, func(oldRow, newRow storage.Row, matches func(storage.Row) bool) error {
		mutations = append(mutations, upsertMutation{oldRow, newRow, matches})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(mutations) == 0 {
		return &types.Result{Type: "affected"}, nil
	}
	if err := types.EnforceForeignKeysOnUpsert(ctx, dbName, table, existingRows, finalRows); err != nil {
		return nil, err
	}
	for _, change := range mutations {
		if change.oldRow == nil {
			if err := enforceUniqueConstraints(dbName, table, schema, []storage.Row{change.newRow}, ctx); err != nil {
				return nil, err
			}
			inserted, err := ctx.Storage.InsertRows(dbName, table, []storage.Row{change.newRow})
			if err != nil {
				return nil, err
			}
			if inserted != 1 {
				return nil, fmt.Errorf("UPSERT expected to insert one row into %q, inserted %d", table, inserted)
			}
			continue
		}
		updated, err := ctx.Storage.UpdateRowsVM(dbName, table, nil, func(raw []byte) (bool, error) {
			_, _, current, err := storage.DecodeRow(raw, schema)
			return err == nil && change.matches(current), err
		}, func(storage.Row) (storage.Row, error) {
			return change.newRow, enforceCheckConstraints(schema, change.newRow)
		}, func(indices []int, rows []storage.Row) error {
			if len(indices) != 1 {
				return fmt.Errorf("UPSERT found %d rows for the conflict key in %q", len(indices), table)
			}
			return enforceUniqueConstraintsReplacing(dbName, table, schema, []storage.Row{change.oldRow}, rows, ctx)
		})
		if err != nil {
			return nil, err
		}
		if updated != 1 {
			return nil, fmt.Errorf("UPSERT expected to update one row in %q, updated %d", table, updated)
		}
	}

	notifyMutation(ctx, dbName, table)
	invalidatePlanCache(ctx, table)
	return &types.Result{Type: "affected", Affected: len(mutations)}, nil
}

// OverlayRows applies INSERT or UPSERT to the transaction's visible row set.
func (c *InsertCommand) OverlayRows(ctx *types.ExecutionContext, schema *storage.TableSchema, base []storage.Row) ([]storage.Row, error) {
	rows, err := c.BuildRows(schema, ctx)
	if err != nil {
		return nil, err
	}
	if err := types.CheckRLSRows(ctx, ctx.Session.CurrentDatabase(), c.stmt.TableName, schema, "INSERT", rows); err != nil {
		return nil, err
	}
	conflict := c.stmt.OnConflict
	if conflict == nil {
		if !c.stmt.OrReplace {
			return append(base, rows...), nil
		}
		conflict = &parser.OnConflictClause{Action: "UPDATE"}
	}
	return applyUpsert(ctx, conflict, schema, base, rows, nil)
}

func applyUpsert(ctx *types.ExecutionContext, conflict *parser.OnConflictClause, schema *storage.TableSchema, existingRows, proposed []storage.Row, write func(oldRow, newRow storage.Row, matches func(storage.Row) bool) error) ([]storage.Row, error) {
	conflictCols := conflict.Columns
	if len(conflictCols) == 0 {
		for _, col := range schema.Columns {
			if col.PrimaryKey {
				conflictCols = append(conflictCols, col.Name)
			}
		}
		if len(conflictCols) == 0 {
			for _, col := range schema.Columns {
				conflictCols = append(conflictCols, col.Name)
			}
		}
	}
	colIdxMap := make(map[string]int, len(schema.Columns))
	for i, col := range schema.Columns {
		colIdxMap[strings.ToLower(col.Name)] = i
	}

	keyFor := func(row storage.Row) string { return buildUpsertConflictKey(row, conflictCols, colIdxMap) }
	conflictMap := make(map[string]int, len(existingRows))
	for idx, row := range existingRows {
		if key := keyFor(row); key != "" {
			conflictMap[key] = idx
		}
	}
	types.EnsureColumnIndex(ctx, schema)
	for _, row := range proposed {
		key := keyFor(row)
		idx, exists := conflictMap[key]
		if !exists {
			if write != nil {
				if err := write(nil, row, nil); err != nil {
					return nil, err
				}
			}
			if key != "" {
				conflictMap[key] = len(existingRows)
			}
			existingRows = append(existingRows, row)
			continue
		}
		if conflict.Action == "NOTHING" {
			continue
		}
		oldRow := existingRows[idx]
		if schema.RLSEnabled {
			if err := types.CheckRLSRows(ctx, ctx.Session.CurrentDatabase(), schema.Name, schema, "UPDATE", []storage.Row{oldRow}); err != nil {
				return nil, err
			}
		}
		newRow, err := updatedUpsertRow(ctx, conflict.Assignments, schema, oldRow, row, colIdxMap)
		if err != nil {
			return nil, err
		}
		if schema.RLSEnabled {
			if err := types.CheckRLSRows(ctx, ctx.Session.CurrentDatabase(), schema.Name, schema, "UPDATE", []storage.Row{newRow}); err != nil {
				return nil, err
			}
		}
		if write != nil {
			if err := write(oldRow, newRow, func(current storage.Row) bool { return keyFor(current) == key }); err != nil {
				return nil, err
			}
		}
		existingRows[idx] = newRow
		delete(conflictMap, key)
		if newKey := keyFor(newRow); newKey != "" {
			conflictMap[newKey] = idx
		}
	}
	return existingRows, nil
}

func updatedUpsertRow(ctx *types.ExecutionContext, assignments []parser.Assignment, schema *storage.TableSchema, oldRow, proposed storage.Row, colIdxMap map[string]int) (storage.Row, error) {
	row := append(storage.Row(nil), oldRow...)
	if len(assignments) == 0 {
		// INSERT OR REPLACE updates every non-NULL input column.
		for i, value := range proposed {
			if value != nil {
				row[i] = value
			}
		}
		return row, nil
	}
	for _, assignment := range assignments {
		col, ok := colIdxMap[strings.ToLower(assignment.Column)]
		if !ok {
			return nil, fmt.Errorf("unknown column '%s'", assignment.Column)
		}
		val, err := types.EvalOperand(assignment.Value, proposed, schema, ctx)
		if err != nil {
			return nil, err
		}
		row[col], err = types.NormalizeForColumn(val, schema.Columns[col])
		if err != nil {
			return nil, err
		}
	}
	return row, nil
}

func buildUpsertConflictKey(row storage.Row, conflictCols []string, colIdxMap map[string]int) string {
	columns := make([]int, len(conflictCols))
	for i, colName := range conflictCols {
		col, ok := colIdxMap[strings.ToLower(colName)]
		if !ok {
			return ""
		}
		columns[i] = col
	}
	return storage.UniqueRowKey(row, columns)
}

// BuildRowsFromSelect evaluates the source query using the caller's statement snapshot.
func (c *InsertCommand) BuildRowsFromSelect(ctx *types.ExecutionContext, schema *storage.TableSchema) ([]storage.Row, error) {
	res, err := ctx.RunSubquery.RunSubquery(ctx, c.stmt.SelectQuery)
	if err != nil {
		return nil, fmt.Errorf("INSERT ... SELECT: %w", err)
	}

	rowsToInsert := make([]storage.Row, 0, len(res.Rows))
	for ri, row := range res.Rows {
		storageRow := make(storage.Row, len(schema.Columns))
		for i := range schema.Columns {
			if i < len(row) {
				val, err := convertStringToValue(row[i], schema.Columns[i])
				if err != nil {
					return nil, fmt.Errorf("INSERT ... SELECT: column '%s': %w", schema.Columns[i].Name, err)
				}
				storageRow[i] = val
			}
		}
		applyDefaults(storageRow, schema, nil)
		if err := applyComputedColumns(storageRow, schema, ctx); err != nil {
			return nil, fmt.Errorf("INSERT ... SELECT: %w", err)
		}
		for j, col := range schema.Columns {
			if col.NotNull && j < len(storageRow) && storageRow[j] == nil {
				return nil, fmt.Errorf("INSERT ... SELECT: NOT NULL constraint failed for column '%s' in row %d", col.Name, ri)
			}
		}
		if err := enforceCheckConstraints(schema, storageRow); err != nil {
			return nil, fmt.Errorf("INSERT ... SELECT: row %d: %w", ri, err)
		}
		rowsToInsert = append(rowsToInsert, storageRow)
	}

	return rowsToInsert, nil
}

func (c *InsertCommand) executeInsertSelect(ctx *types.ExecutionContext, dbName string, schema *storage.TableSchema) (*types.Result, error) {
	rowsToInsert, err := c.BuildRowsFromSelect(ctx, schema)
	if err != nil {
		return nil, err
	}

	if err := types.CheckRLSRows(ctx, dbName, c.stmt.TableName, schema, "INSERT", rowsToInsert); err != nil {
		return nil, err
	}
	if c.stmt.OnConflict != nil {
		return c.executeUpsert(ctx, dbName, schema, rowsToInsert)
	}
	if err := types.EnforceForeignKeysOnInsert(ctx, dbName, c.stmt.TableName, rowsToInsert); err != nil {
		return nil, err
	}
	if err := enforceUniqueConstraints(dbName, c.stmt.TableName, schema, rowsToInsert, ctx); err != nil {
		return nil, err
	}
	if schema.PartitionBy != nil {
		return c.executePartitionedInsert(ctx, dbName, schema, rowsToInsert)
	}

	affected, err := ctx.Storage.InsertRows(dbName, c.stmt.TableName, rowsToInsert)
	if err != nil {
		return nil, err
	}

	notifyMutation(ctx, dbName, c.stmt.TableName)
	invalidatePlanCache(ctx, c.stmt.TableName)

	if c.stmt.Returning != nil {
		return c.executeReturning(ctx, dbName, schema, rowsToInsert)
	}

	return &types.Result{Type: "affected", Affected: affected}, nil
}

func (c *InsertCommand) executeReturning(ctx *types.ExecutionContext, dbName string, schema *storage.TableSchema, insertedRows []storage.Row) (*types.Result, error) {
	return executeReturningGeneric(insertedRows, c.stmt.Returning, schema, ctx)
}

func convertStringToValue(s string, col storage.ColumnSchema) (storage.Value, error) {
	switch strings.ToUpper(col.Type) {
	case "INT":
		val, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("cannot convert '%s' to INT", s)
		}
		return val, nil
	case "FLOAT":
		val, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, fmt.Errorf("cannot convert '%s' to FLOAT", s)
		}
		return val, nil
	case "BOOL":
		val, err := strconv.ParseBool(s)
		if err != nil {
			return nil, fmt.Errorf("cannot convert '%s' to BOOL", s)
		}
		return val, nil
	case "TEXT", "VARCHAR":
		return s, nil
	default:
		return s, nil
	}
}

// applyDefaults fills in DEFAULT values for columns that were not specified
func applyDefaults(row storage.Row, schema *storage.TableSchema, specifiedCols map[int]bool) {
	for i, col := range schema.Columns {
		if row[i] == nil && col.Default != nil && !specifiedCols[i] {
			row[i] = *col.Default
		}
	}
}

// applyComputedColumns evaluates computed column expressions and sets the values.
func applyComputedColumns(row storage.Row, schema *storage.TableSchema, ctx *types.ExecutionContext) error {
	for i, col := range schema.Columns {
		if col.IsComputed && col.ComputedExpr != "" {
			expr, err := parser.ParseExpression(col.ComputedExpr)
			if err != nil {
				return fmt.Errorf("parsing computed expression for column '%s': %w", col.Name, err)
			}
			val, err := types.EvalOperand(expr, row, schema, ctx)
			if err != nil {
				return fmt.Errorf("evaluating computed expression for column '%s': %w", col.Name, err)
			}
			converted, err := types.NormalizeForColumn(val, col)
			if err != nil {
				return fmt.Errorf("normalizing computed expression for column '%s': %w", col.Name, err)
			}
			row[i] = converted
		}
	}
	return nil
}

// executePartitionedInsert routes rows to the correct partition for a partitioned table.
func (c *InsertCommand) executePartitionedInsert(ctx *types.ExecutionContext, dbName string, schema *storage.TableSchema, rowsToInsert []storage.Row) (*types.Result, error) {
	pt := storage.NewPartitionedTable(schema)
	if pt == nil {
		return nil, fmt.Errorf("table '%s' has partition spec but could not initialize partition routing", c.stmt.TableName)
	}

	// Group rows by target partition
	routes := make(map[string][]storage.Row)
	for _, row := range rowsToInsert {
		targetTable, err := pt.InsertRoute(row)
		if err != nil {
			return nil, fmt.Errorf("partition routing: %w", err)
		}
		routes[targetTable] = append(routes[targetTable], row)
	}

	totalAffected := 0
	for targetTable, rows := range routes {
		part, err := ctx.Storage.GetTableSchema(dbName, targetTable)
		if err != nil {
			return nil, err
		}
		if err = types.CheckRLSRows(ctx, dbName, targetTable, part, "INSERT", rows); err != nil {
			return nil, err
		}
		affected, err := ctx.Storage.InsertRows(dbName, targetTable, rows)
		if err != nil {
			return nil, fmt.Errorf("insert into partition '%s': %w", targetTable, err)
		}
		totalAffected += affected
	}

	notifyMutation(ctx, dbName, c.stmt.TableName)
	invalidatePlanCache(ctx, c.stmt.TableName)
	types.FireTriggers(ctx, dbName, c.stmt.TableName, "INSERT")

	return &types.Result{Type: "affected", Affected: totalAffected}, nil
}
