package executor

import (
	"fmt"
	"strconv"
	"strings"

	"vaultdb/internal/core/executor/eval"
	"vaultdb/internal/core/executor/types"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
)

const maxCTEIterations = 100

// ExecuteCTEStatement materializes each definition once in its query scope.
func ExecuteCTEStatement(stmt *parser.CTEStatement, ctx *ExecutionContext) (*Result, error) {
	db, err := requireCurrentDB(ctx)
	if err != nil {
		return nil, err
	}

	names := make(map[string]bool, len(stmt.CTEs))
	for _, definition := range stmt.CTEs {
		if names[definition.Name] {
			return nil, fmt.Errorf("CTE '%s' is defined more than once", definition.Name)
		}
		if ctx.Storage.TableExists(db, definition.Name) {
			return nil, fmt.Errorf("CTE '%s' conflicts with an existing table", definition.Name)
		}
		names[definition.Name] = true
	}

	queryCtx := ctx.WithCTEScope(db)
	for _, definition := range stmt.CTEs {
		if stmt.Recursive {
			if err := executeRecursiveCTE(queryCtx, db, definition); err != nil {
				return nil, fmt.Errorf("recursive CTE '%s': %w", definition.Name, err)
			}
			continue
		}

		result, err := queryCtx.RunSubquery.RunSubquery(queryCtx, definition.Query)
		if err != nil {
			return nil, fmt.Errorf("CTE '%s': %w", definition.Name, err)
		}
		relation, err := materializeCTE(db, definition, definition.Query, result)
		if err != nil {
			return nil, fmt.Errorf("CTE '%s': %w", definition.Name, err)
		}
		queryCtx.AddCTERelation(relation)
	}

	return queryCtx.RunSubquery.RunSubquery(queryCtx, stmt.Body)
}

func materializeCTE(db string, cte parser.CTEDefinition, query parser.Statement, result *Result) (*types.CTERelation, error) {
	if result == nil || result.Type != "rows" {
		return nil, fmt.Errorf("query must return rows")
	}
	names := result.Columns
	if len(cte.Columns) > 0 {
		if len(cte.Columns) != len(names) {
			return nil, fmt.Errorf("expected %d columns, got %d", len(cte.Columns), len(names))
		}
		names = cte.Columns
	}
	columns := make([]storage.ColumnSchema, len(names))
	selectStmt, _ := query.(*parser.SelectStatement)
	for i, name := range names {
		columnType := "TEXT"
		if result.Schema != nil && i < len(result.Schema.Columns) {
			columnType = result.Schema.Columns[i].Type
		} else if selectStmt != nil && i < len(selectStmt.Columns) {
			columnType = eval.InferTypeFromExpr(selectStmt.Columns[i].Expr, nil)
		}
		columns[i] = storage.ColumnSchema{Name: name, Type: columnType}
	}
	relation := &types.CTERelation{
		Schema: storage.TableSchema{Name: cte.Name, Database: db, Columns: columns},
		Rows:   make([]storage.Row, 0, len(result.Rows)),
	}
	for _, values := range result.Rows {
		if err := appendCTERow(relation, values); err != nil {
			return nil, err
		}
	}
	return relation, nil
}

func appendCTERow(relation *types.CTERelation, values []string) error {
	columns := relation.Schema.Columns
	if len(values) != len(columns) {
		return fmt.Errorf("expected %d row values, got %d", len(columns), len(values))
	}
	row := make(storage.Row, len(values))
	for i, value := range values {
		col := columns[i]
		typed, err := eval.ConvertStringValue(value, col)
		if err == nil {
			row[i] = typed
		} else if value != "" {
			// A projected value can be masked or have an inferred type that
			// differs from the runtime type. Keep its evaluated value.
			row[i] = value
		}
	}
	relation.Rows = append(relation.Rows, row)
	return nil
}

func executeRecursiveCTE(ctx *ExecutionContext, db string, cte parser.CTEDefinition) error {
	setOp, ok := cte.Query.(*parser.SetOperationStatement)
	if !ok {
		return fmt.Errorf("recursive CTE query must be a UNION ALL")
	}
	if setOp.Op != "UNION ALL" {
		return fmt.Errorf("recursive CTE only supports UNION ALL, got %s", setOp.Op)
	}

	anchor, err := ctx.RunSubquery.RunSubquery(ctx, setOp.Left)
	if err != nil {
		return fmt.Errorf("anchor: %w", err)
	}
	relation, err := materializeCTE(db, cte, setOp.Left, anchor)
	if err != nil {
		return fmt.Errorf("anchor: %w", err)
	}
	ctx.AddCTERelation(relation)

	visited := make(map[string]bool, len(anchor.Rows))
	for _, row := range anchor.Rows {
		visited[rowKeyStr(row)] = true
	}

	for range maxCTEIterations {
		before := len(relation.Rows)
		member, err := ctx.RunSubquery.RunSubquery(ctx, setOp.Right)
		if err != nil {
			return fmt.Errorf("recursive member: %w", err)
		}
		if member == nil || member.Type != "rows" || len(member.Columns) != len(relation.Schema.Columns) {
			return fmt.Errorf("recursive member must return %d columns", len(relation.Schema.Columns))
		}
		for _, row := range member.Rows {
			key := rowKeyStr(row)
			if visited[key] {
				continue
			}
			visited[key] = true
			if err := appendCTERow(relation, row); err != nil {
				return fmt.Errorf("recursive member: %w", err)
			}
		}
		if len(relation.Rows) == before {
			return nil
		}
	}
	return fmt.Errorf("exceeded maximum allowed iterations (%d)", maxCTEIterations)
}

func rowKeyStr(row []string) string {
	var key strings.Builder
	for _, value := range row {
		key.WriteString(strconv.Itoa(len(value)))
		key.WriteByte(':')
		key.WriteString(value)
	}
	return key.String()
}

// ExecuteSelectWithCTE executes SELECT with inline CTE definitions.
func ExecuteSelectWithCTE(stmt *parser.SelectStatement, ctx *ExecutionContext) (*Result, error) {
	if len(stmt.CTEs) == 0 {
		return ctx.RunSubquery.RunSubquery(ctx, stmt)
	}
	body := *stmt
	body.CTEs = nil
	return ExecuteCTEStatement(&parser.CTEStatement{CTEs: stmt.CTEs, Body: &body}, ctx)
}

// FormatCTEResult formats the CTE result for output.
func FormatCTEResult(res *Result) *Result {
	if res == nil {
		return &Result{Type: "message", Message: "CTE executed successfully"}
	}
	return res
}
