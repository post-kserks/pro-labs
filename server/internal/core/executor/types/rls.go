package types

import (
	"fmt"
	"strings"
	"sync"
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

// Compiled policy expressions live only for one predicate/operator. Deferred
// parsing preserves the old row-dependent policy ordering and first error.
// In particular an invalid, unreachable policy must never reject a row.
type lazyRLSPolicy struct {
	policy storage.RLSPolicy
	once   sync.Once
	expr   parser.Expression
	err    error
}

func (p *lazyRLSPolicy) expression(parse func(string) (parser.Expression, error)) (parser.Expression, error) {
	p.once.Do(func() {
		if p.policy.UsingExpr == "" {
			p.err = fmt.Errorf("RLS policy %q has no USING condition", p.policy.Name)
			return
		}
		p.expr, p.err = parse(p.policy.UsingExpr)
		if p.err != nil {
			p.err = fmt.Errorf("RLS policy '%s': invalid expression: %w", p.policy.Name, p.err)
		}
	})
	return p.expr, p.err
}

// PrepareRLSPredicate binds the policy evaluation to the actual catalog name.
// The supplied schema may use a query alias.
func PrepareRLSPredicate(ctx *ExecutionContext, db, table string, schema *storage.TableSchema, action string) (func(storage.Row) (bool, error), error) {
	return prepareRLSPredicate(ctx, db, table, schema, action, parser.ParseExpression)
}

func prepareRLSPredicate(ctx *ExecutionContext, db, table string, schema *storage.TableSchema, action string, parse func(string) (parser.Expression, error)) (func(storage.Row) (bool, error), error) {
	if !schema.RLSEnabled {
		return nil, nil
	}
	if err := ctx.CheckRLSRecursion(db, table); err != nil {
		return nil, err
	}
	if len(schema.Policies) == 0 {
		return nil, fmt.Errorf("RLS is enabled on table '%s' but no policies are defined", table)
	}

	// PGWire's startup user is client supplied. Only a verified token role
	// (or a trusted embedded session role) may select a non-public policy.
	var role string
	if identity, ok := ctx.Session.(interface {
		GetRole() string
		GetToken() string
	}); ok {
		role = identity.GetRole()
		if m := ctx.Session.GetAuthManager(); m != nil && m.Enabled() {
			role = m.GetTokenRole(identity.GetToken())
		}
	}
	applicable := make([]lazyRLSPolicy, 0, len(schema.Policies))
	for _, policy := range schema.Policies {
		// Older definitions discarded FOR. Never reinterpret them as ALL.
		if policy.Action != "ALL" && policy.Action != action {
			continue
		}
		if !strings.EqualFold(policy.ToUser, "public") && (role == "" || role != policy.ToUser) {
			continue
		}
		applicable = append(applicable, lazyRLSPolicy{policy: policy})
	}
	policyCtx := *ctx.WithoutCTEs()
	// Persisted SQL cannot access the invoking query’s outer rows.
	policyCtx.outer = nil
	policyCtx.OldRow, policyCtx.NewRow = nil, nil
	if policyCtx.rlsCycle == nil {
		policyCtx.TrackRLSCycles()
	}
	policyCtx.rlsRelation = &rlsRelation{db: db, table: table, parent: ctx.rlsRelation}
	columnIndex := eval.BuildColumnIndex(schema)
	return func(row storage.Row) (bool, error) {
		for i := range applicable {
			expr, err := applicable[i].expression(parse)
			if err != nil {
				return false, err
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
func PrepareMutationPredicate(ctx *ExecutionContext, db, table string, schema *storage.TableSchema, where parser.Expression, action string) (func(storage.Row) (bool, error), error) {
	visible, err := PrepareRLSPredicate(ctx, db, table, schema, action)
	if err != nil {
		return nil, err
	}
	// One predicate belongs to one serial mutation scan. RunCorrelated
	// isolates nested SELECT state so the caller's column index stays valid.
	rowCtx := *ctx
	rowCtx.ColumnIndex = eval.BuildColumnIndex(schema)
	return func(row storage.Row) (bool, error) {
		if visible != nil {
			allowed, err := visible(row)
			if err != nil || !allowed {
				return false, err
			}
		}
		return EvalExpr(where, row, schema, &rowCtx)
	}, nil
}

// CheckRLSRows checks proposed rows before queuing or publishing a write.
// Without a separate WITH CHECK clause the applicable USING predicates must
// also hold for the new row. Reject the entire statement on a denied row.
func CheckRLSRows(ctx *ExecutionContext, db, table string, schema *storage.TableSchema, action string, rows []storage.Row) error {
	if !schema.RLSEnabled {
		return nil
	}
	allowed, err := PrepareRLSPredicate(ctx, db, table, schema, action)
	if err != nil {
		return err
	}
	for _, row := range rows {
		ok, err := allowed(row)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("RLS policy denies %s on %s.%s", action, db, table)
		}
	}
	return nil
}

// FilterRowsWithRLS applies SELECT visibility to rows before use in a query or export.
func FilterRowsWithRLS(rows []storage.Row, schema *storage.TableSchema, ctx *ExecutionContext, dbName, tableName string) ([]storage.Row, error) {
	predicate, err := PrepareRLSPredicate(ctx, dbName, tableName, schema, "SELECT")
	if err != nil {
		return nil, err
	}
	if predicate == nil {
		return rows, nil
	}

	filtered := make([]storage.Row, 0, len(rows))
	for _, row := range rows {
		visible, err := predicate(row)
		if err != nil {
			return nil, err
		}
		if visible {
			filtered = append(filtered, row)
		}
	}
	return filtered, nil
}
