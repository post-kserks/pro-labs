package types

import (
	"fmt"
	"sync/atomic"

	"vaultdb/internal/core/executor/eval"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
)

type rlsRelation struct {
	db, table string
	parent    *rlsRelation
}

type rlsCycleError struct {
	db, table string
}

func (e *rlsCycleError) Error() string {
	return fmt.Sprintf("recursive RLS policy on %s.%s", e.db, e.table)
}

// TrackRLSCycles makes a recursion error visible to the entire statement, even
// if an operator treats nested expression errors as missing values.
func (ctx *ExecutionContext) TrackRLSCycles() {
	ctx.rlsCycle = new(atomic.Pointer[rlsCycleError])
}

func (ctx *ExecutionContext) RLSCycle() error {
	if ctx.rlsCycle != nil {
		if cycle := ctx.rlsCycle.Load(); cycle != nil {
			return cycle
		}
	}
	return nil
}

func (ctx *ExecutionContext) EvaluatingRLSPolicy() bool {
	return ctx.rlsRelation != nil
}

func (ctx *ExecutionContext) CheckRLSRecursion(db, table string) error {
	for active := ctx.rlsRelation; active != nil; active = active.parent {
		if active.db == db && active.table == table {
			cycle := &rlsCycleError{db: db, table: table}
			if ctx.rlsCycle != nil {
				ctx.rlsCycle.CompareAndSwap(nil, cycle)
			}
			return cycle
		}
	}
	return nil
}

// PrepareRLSPredicate binds the policy evaluation to the actual catalog name.
// The supplied schema may use a query alias.
func PrepareRLSPredicate(ctx *ExecutionContext, db, table string, schema *storage.TableSchema) (func(storage.Row) (bool, error), error) {
	if !schema.RLSEnabled {
		return nil, nil
	}
	if err := ctx.CheckRLSRecursion(db, table); err != nil {
		return nil, err
	}
	if len(schema.Policies) == 0 {
		return nil, fmt.Errorf("RLS is enabled on table '%s' but no policies are defined", table)
	}

	policyCtx := *ctx.WithoutCTEs()
	if policyCtx.rlsCycle == nil {
		policyCtx.TrackRLSCycles()
	}
	policyCtx.rlsRelation = &rlsRelation{db: db, table: table, parent: ctx.rlsRelation}
	columnIndex := eval.BuildColumnIndex(schema)
	return func(row storage.Row) (bool, error) {
		for _, policy := range schema.Policies {
			if policy.UsingExpr == "" {
				return true, nil
			}
			expr, err := parser.ParseExpression(policy.UsingExpr)
			if err != nil {
				return false, fmt.Errorf("RLS policy '%s': invalid expression: %w", policy.Name, err)
			}
			rowCtx := policyCtx
			rowCtx.ColumnIndex = columnIndex
			result, err := EvalOperand(expr, row, schema, &rowCtx)
			if cycle := rowCtx.RLSCycle(); cycle != nil {
				return false, cycle
			}
			if rowCtx.Ctx != nil {
				if err := rowCtx.Ctx.Err(); err != nil {
					return false, err
				}
			}
			if allowed, ok := result.(bool); err == nil && ok && allowed {
				return true, nil
			}
		}
		return false, nil
	}, nil
}

// PrepareMutationPredicate applies RLS before the statement's WHERE predicate.
func PrepareMutationPredicate(ctx *ExecutionContext, db, table string, schema *storage.TableSchema, where parser.Expression) (func(storage.Row) (bool, error), error) {
	visible, err := PrepareRLSPredicate(ctx, db, table, schema)
	if err != nil {
		return nil, err
	}
	columnIndex := eval.BuildColumnIndex(schema)
	return func(row storage.Row) (bool, error) {
		if visible != nil {
			allowed, err := visible(row)
			if err != nil || !allowed {
				return false, err
			}
		}
		rowCtx := *ctx
		rowCtx.ColumnIndex = columnIndex
		return EvalExpr(where, row, schema, &rowCtx)
	}, nil
}
