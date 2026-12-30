package types

import (
	"fmt"
	"strings"

	"vaultdb/internal/core/executor/eval"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
)

// outerRow is valid only for the synchronous evaluation of a subquery.
type outerRow struct {
	schema *storage.TableSchema
	row    storage.Row
	parent *outerRow
}

// RunCorrelated isolates per-SELECT caches. Bind outer names only after the
// inner FROM and JOIN schemas are known, without rewriting the parsed query.
func (ctx *ExecutionContext) RunCorrelated(stmt parser.Statement, row storage.Row, schema *storage.TableSchema) (*Result, error) {
	child := *ctx
	child.ColumnIndex, child.WindowCols, child.FtsQuery = nil, nil, ""
	if schema != nil {
		child.outer = &outerRow{schema, row, ctx.outer}
	}
	return child.RunSubquery.RunSubquery(&child, stmt)
}

// ResolveScopedColumn searches from the innermost relation outwards. A local
// alias hides the same outer alias even if its column does not exist.
func (ctx *ExecutionContext) ResolveScopedColumn(ref *parser.ColumnRef, row storage.Row, schema *storage.TableSchema) (any, error) {
	scope := outerRow{schema, row, ctx.outer}
	idx := ctx.ColumnIndex
	for s := &scope; s != nil; s = s.parent {
		if s.schema != nil {
			if ref.Table == "" {
				if v, err := eval.ResolveColumn(s.row, s.schema, ref.Name, idx); err == nil {
					return v, nil
				}
			} else if strings.EqualFold(s.schema.Name, ref.Table) {
				return eval.ResolveColumn(s.row, s.schema, ref.Name, idx)
			} else {
				// A joined row stores the alias in each column name.
				for _, col := range s.schema.Columns {
					if alias, _, ok := strings.Cut(col.Name, "."); ok && strings.EqualFold(alias, ref.Table) {
						return eval.ResolveColumn(s.row, s.schema, ref.Table+"."+ref.Name, idx)
					}
				}
			}
		}
		idx = nil
	}
	return nil, fmt.Errorf("unknown column '%s'", ref.Name)
}

func (ctx *ExecutionContext) HasOuterRow() bool { return ctx.outer != nil }
