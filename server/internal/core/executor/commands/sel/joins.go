package sel

import (
	"fmt"
	"strconv"
	"strings"

	"vaultdb/internal/core/executor/eval"
	"vaultdb/internal/core/executor/types"
	"vaultdb/internal/core/storage"
)

func (c *SelectCommand) executeJoins(ctx *types.ExecutionContext, dbName string, leftSchema *storage.TableSchema, leftRows []storage.Row) (*storage.TableSchema, []storage.Row, error) {
	currentSchema := leftSchema
	currentRows := leftRows
	// Reusable buffer for building combined rows during join iteration.
	var combinedBuf storage.Row

	// ON can reference any earlier join. Preserve the order in the parsed query.
	for _, join := range c.stmt.Joins {
		if ctx.CTERelation(dbName, join.TableName) == nil {
			if err := ctx.CheckRLSRecursion(dbName, join.TableName); err != nil {
				return nil, nil, err
			}
		}
		if !ctx.RelationExists(dbName, join.TableName) {
			return nil, nil, fmt.Errorf("joined table '%s' does not exist", join.TableName)
		}
		rightSchema, err := ctx.RelationSchema(dbName, join.TableName)
		if err != nil {
			return nil, nil, err
		}
		rightName := rightSchema.Name
		if join.Alias != "" {
			rightName = join.Alias
		}

		rightRows, err := ctx.ReadVisibleRows(dbName, join.TableName)
		if err != nil {
			return nil, nil, err
		}
		rightRows, err = types.FilterRowsWithRLS(rightRows, rightSchema, ctx, dbName, join.TableName)
		if err != nil {
			return nil, nil, err
		}

		combinedSchema := &storage.TableSchema{
			Name:    "JOIN_RESULT",
			Columns: make([]storage.ColumnSchema, 0, len(currentSchema.Columns)+len(rightSchema.Columns)),
		}
		for _, col := range currentSchema.Columns {
			newCol := col
			if !strings.Contains(newCol.Name, ".") && currentSchema.Name != "JOIN_RESULT" {
				newCol.Name = currentSchema.Name + "." + col.Name
			}
			combinedSchema.Columns = append(combinedSchema.Columns, newCol)
		}
		for _, col := range rightSchema.Columns {
			newCol := col
			newCol.Name = rightName + "." + col.Name
			combinedSchema.Columns = append(combinedSchema.Columns, newCol)
		}

		if err := validateJoinCondition(combinedSchema, join.Condition); err != nil {
			return nil, nil, fmt.Errorf("JOIN %s ON: %w", join.TableName, err)
		}
		if joined, ok := tryHashEquiJoin(join.Type, join.Condition, combinedSchema, len(currentSchema.Columns), currentRows, rightRows); ok {
			currentSchema, currentRows = combinedSchema, joined
			continue
		}
		joinCtx := *ctx
		joinCtx.ColumnIndex = eval.BuildColumnIndex(combinedSchema)

		newRows := make([]storage.Row, 0)

		switch join.Type {
		case "CROSS":
			for _, lrow := range currentRows {
				for _, rrow := range rightRows {
					combinedBuf = append(append(combinedBuf[:0], lrow...), rrow...)
					newRows = append(newRows, storage.Row(append(storage.Row{}, combinedBuf...)))
				}
			}

		case "INNER", "":
			for _, lrow := range currentRows {
				for _, rrow := range rightRows {
					combinedBuf = append(append(combinedBuf[:0], lrow...), rrow...)
					ok, err := types.EvalExpr(join.Condition, combinedBuf, combinedSchema, &joinCtx)
					if err != nil {
						return nil, nil, fmt.Errorf("JOIN %s ON: %w", join.TableName, err)
					}
					if ok {
						newRows = append(newRows, storage.Row(append(storage.Row{}, combinedBuf...)))
					}
				}
			}

		case "LEFT":
			rightNulls := make(storage.Row, len(rightSchema.Columns))
			for _, lrow := range currentRows {
				matched := false
				for _, rrow := range rightRows {
					combinedBuf = append(append(combinedBuf[:0], lrow...), rrow...)
					ok, err := types.EvalExpr(join.Condition, combinedBuf, combinedSchema, &joinCtx)
					if err != nil {
						return nil, nil, fmt.Errorf("JOIN %s ON: %w", join.TableName, err)
					}
					if ok {
						newRows = append(newRows, storage.Row(append(storage.Row{}, combinedBuf...)))
						matched = true
					}
				}
				if !matched {
					newRows = append(newRows, append(append(storage.Row{}, lrow...), rightNulls...))
				}
			}

		case "RIGHT":
			leftNulls := make(storage.Row, len(currentSchema.Columns))
			for _, rrow := range rightRows {
				matched := false
				for _, lrow := range currentRows {
					combinedBuf = append(append(combinedBuf[:0], lrow...), rrow...)
					ok, err := types.EvalExpr(join.Condition, combinedBuf, combinedSchema, &joinCtx)
					if err != nil {
						return nil, nil, fmt.Errorf("JOIN %s ON: %w", join.TableName, err)
					}
					if ok {
						newRows = append(newRows, storage.Row(append(storage.Row{}, combinedBuf...)))
						matched = true
					}
				}
				if !matched {
					newRows = append(newRows, append(append(storage.Row{}, leftNulls...), rrow...))
				}
			}

		case "FULL":
			leftNulls := make(storage.Row, len(currentSchema.Columns))
			rightNulls := make(storage.Row, len(rightSchema.Columns))
			rightMatched := make(map[int]bool)

			for _, lrow := range currentRows {
				lmatched := false
				for ri, rrow := range rightRows {
					combinedBuf = append(append(combinedBuf[:0], lrow...), rrow...)
					ok, err := types.EvalExpr(join.Condition, combinedBuf, combinedSchema, &joinCtx)
					if err != nil {
						return nil, nil, fmt.Errorf("JOIN %s ON: %w", join.TableName, err)
					}
					if ok {
						newRows = append(newRows, storage.Row(append(storage.Row{}, combinedBuf...)))
						lmatched = true
						rightMatched[ri] = true
					}
				}
				if !lmatched {
					newRows = append(newRows, append(append(storage.Row{}, lrow...), rightNulls...))
				}
			}

			for ri, rrow := range rightRows {
				if !rightMatched[ri] {
					newRows = append(newRows, append(append(storage.Row{}, leftNulls...), rrow...))
				}
			}

		}

		currentSchema = combinedSchema
		currentRows = newRows
	}

	return currentSchema, currentRows, nil
}

func compareResultCells(a, b string) int {
	af, aerr := strconv.ParseFloat(a, 64)
	bf, berr := strconv.ParseFloat(b, 64)
	if aerr == nil && berr == nil {
		switch {
		case af < bf:
			return -1
		case af > bf:
			return 1
		default:
			return 0
		}
	}
	return strings.Compare(a, b)
}
