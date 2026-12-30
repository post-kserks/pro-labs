package dml

// DELETE command implementation.

import (
	"fmt"
	"slices"
	"sort"

	"vaultdb/internal/core/executor/types"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
)

type DeleteCommand struct {
	stmt *parser.DeleteStatement
}

// SetStmt sets the statement for this command.
func (c *DeleteCommand) SetStmt(stmt *parser.DeleteStatement) { c.stmt = stmt }

func init() {
	types.RegisterCommand("DELETE", func(stmt parser.Statement) types.Command {
		return &DeleteCommand{stmt: stmt.(*parser.DeleteStatement)}
	})
}

func (c *DeleteCommand) Execute(ctx *types.ExecutionContext) (*types.Result, error) {
	dbName, err := types.RequireCurrentDB(ctx)
	if err != nil {
		return nil, err
	}
	if err := enforceRLSPolicies(ctx, dbName, c.stmt.TableName); err != nil {
		return nil, err
	}
	activeTx := ctx.Session.GetActiveTx()
	if !ctx.InCommitApply && activeTx != nil && activeTx.State == txmanager.TxActive {
		return c.bufferDelete(ctx, dbName, activeTx)
	}
	return c.ExecuteImmediate(ctx)
}

func (c *DeleteCommand) bufferDelete(ctx *types.ExecutionContext, dbName string, tx *txmanager.Transaction) (*types.Result, error) {
	frozen, err := types.FreezeDelete(c.stmt, ctx)
	if err != nil {
		return nil, err
	}
	schema, err := ctx.Storage.GetTableSchema(dbName, frozen.TableName)
	if err != nil {
		return nil, err
	}
	rows, err := ctx.ReadVisibleRows(dbName, frozen.TableName)
	if err != nil {
		return nil, err
	}
	match, err := types.PrepareMutationPredicate(ctx, dbName, frozen.TableName, schema, frozen.Where, "DELETE")
	if err != nil {
		return nil, err
	}
	var indices []int
	var deletedRows []storage.Row
	for i, row := range rows {
		matches, err := match(row)
		if err != nil {
			return nil, err
		}
		if matches {
			indices = append(indices, i)
			deletedRows = append(deletedRows, row)
		}
	}
	// Commit re-plans against the write batch and enforces RESTRICT there.
	plan, err := types.PlanCascadeDeletes(ctx, dbName, frozen.TableName, indices, deletedRows, ctx.ReadVisibleRows, false)
	if err != nil {
		return nil, err
	}
	positions := make(map[string][]int, len(plan))
	for _, step := range plan {
		positions[step.Table] = step.Positions
	}
	ctx.TxManager.AddOp(tx, txmanager.PendingOp{
		Type:            "delete",
		DB:              dbName,
		Table:           frozen.TableName,
		Payload:         frozen,
		Row:             deletedRows,
		DeletePositions: positions,
	})
	return &types.Result{
		Type:    "message",
		Message: fmt.Sprintf("Buffered DELETE (tx %d). Not committed yet.", tx.ID),
	}, nil
}

// ExecuteImmediate applies the DELETE immediately (skips tx buffering).
func (c *DeleteCommand) ExecuteImmediate(ctx *types.ExecutionContext) (*types.Result, error) {
	dbName, err := types.RequireCurrentDB(ctx)
	if err != nil {
		return c.executeImmediateInner(ctx)
	}
	var result *types.Result
	original := ctx.Storage
	err = storage.AtomicWrite(original, 0, ctx.Session.GetVariable("synchronous_commit") == "off", ctx.WAL, func(store storage.StorageEngine) error {
		ctx.Storage = store
		defer func() { ctx.Storage = original }()
		return types.MutateUnderTableLock(ctx, dbName, c.stmt.TableName, func() error {
			var err error
			result, err = c.executeImmediateInner(ctx)
			return err
		})
	})
	return result, err
}

func (c *DeleteCommand) executeImmediateInner(ctx *types.ExecutionContext) (*types.Result, error) {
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

	schema, err := ctx.Storage.GetTableSchema(dbName, c.stmt.TableName)
	if err != nil {
		return nil, err
	}

	var positions []int
	if c.stmt.Where != nil {
		pos, ok := tryIndexLookup(ctx, dbName, c.stmt.TableName, c.stmt.Where)
		if ok && pos != nil {
			positions = pos
		}
	}

	var deletedRows []storage.Row
	var cascades []types.CascadeDelete
	var directPositions []int
	match, err := types.PrepareMutationPredicate(ctx, dbName, c.stmt.TableName, schema, c.stmt.Where, "DELETE")
	if err != nil {
		return nil, err
	}

	affected, err := ctx.Storage.DeleteRowsVM(dbName, c.stmt.TableName, positions, func(rawTuple []byte) (bool, error) {
		if c.stmt.Where == nil && !schema.RLSEnabled {
			return true, nil
		}
		_, _, row, errRow := storage.DecodeRow(rawTuple, schema)
		if errRow != nil {
			return false, errRow
		}
		return match(row)
	}, func(indices []int, rows []storage.Row) error {
		plan, err := types.PlanCascadeDeletes(ctx, dbName, c.stmt.TableName, indices, rows, ctx.Storage.ReadCurrentRows, true)
		if err != nil {
			return err
		}
		cascades = plan
		directPositions = indices
		deletedRows = append(deletedRows, rows...)
		return nil
	})

	if err != nil {
		return nil, err
	}

	for _, cascade := range cascades {
		positions := cascade.Positions
		if cascade.Table == c.stmt.TableName {
			positions = remainingDeletePositions(positions, directPositions)
		}
		if len(positions) == 0 {
			continue
		}
		deleted, err := ctx.Storage.DeleteRows(dbName, cascade.Table, positions)
		if err != nil {
			return nil, fmt.Errorf("cascade delete from %q: %w", cascade.Table, err)
		}
		if deleted != len(positions) {
			return nil, fmt.Errorf("cascade delete from %q affected %d rows, expected %d", cascade.Table, deleted, len(positions))
		}
		if cascade.Table != c.stmt.TableName {
			notifyMutation(ctx, dbName, cascade.Table)
			invalidatePlanCache(ctx, cascade.Table)
		}
	}

	notifyMutation(ctx, dbName, c.stmt.TableName)
	invalidatePlanCache(ctx, c.stmt.TableName)

	types.FireTriggers(ctx, dbName, c.stmt.TableName, "DELETE")

	if c.stmt.Returning != nil {
		return c.executeReturningDelete(ctx, dbName, schema, nil, deletedRows)
	}

	return &types.Result{Type: "affected", Affected: affected}, nil
}

func (c *DeleteCommand) executeReturningDelete(ctx *types.ExecutionContext, dbName string, schema *storage.TableSchema, indices []int, deletedRows []storage.Row) (*types.Result, error) {
	return executeReturningGeneric(deletedRows, c.stmt.Returning, schema, ctx)
}

func remainingDeletePositions(positions, deleted []int) []int {
	deleted = slices.Clone(deleted)
	slices.Sort(deleted)
	deleted = slices.Compact(deleted)
	remaining := positions[:0]
	for _, pos := range positions {
		offset := sort.SearchInts(deleted, pos)
		if offset < len(deleted) && deleted[offset] == pos {
			continue
		}
		// The root DELETE already removed the preceding selected rows.
		remaining = append(remaining, pos-offset)
	}
	return remaining
}
