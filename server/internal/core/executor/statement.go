package executor

import (
	"errors"
	"fmt"

	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
)

// executeStatement shares the top-level publication barrier with nested SQL.
func executeStatement(ctx *ExecutionContext, stmt parser.Statement) (result *Result, err error) {
	if stmt == nil {
		return nil, fmt.Errorf("nil statement")
	}
	if err := ctx.RLSCycle(); err != nil {
		return nil, err
	}
	defer func() {
		if cycle := ctx.RLSCycle(); cycle != nil {
			result, err = nil, cycle
		}
	}()
	if ctx.EvaluatingRLSPolicy() {
		switch stmt.StatementType() {
		case "SELECT", "SET_OPERATION", "CTE":
		default:
			return nil, fmt.Errorf("%s is not allowed in an RLS policy", stmt.StatementType())
		}
	}
	if ctx.Ctx != nil {
		if err := ctx.Ctx.Err(); err != nil {
			return nil, err
		}
	}
	tx := ctx.Session.GetActiveTx()
	catalogWrite := changesCatalog(stmt)
	if tx != nil && !ctx.InCommitApply {
		switch stmt.StatementType() {
		case "COMMIT", "ROLLBACK":
			// A terminal command must clean up even after a schema conflict.
		case "MERGE", "COPY":
			if writesRows(stmt) {
				return nil, fmt.Errorf("%s is unsupported within an explicit transaction", stmt.StatementType())
			}
			fallthrough
		default:
			if catalogWrite {
				return nil, fmt.Errorf("%s is unsupported within an explicit transaction", stmt.StatementType())
			}
			if err := ctx.TxManager.CheckCatalog(tx); err != nil {
				return nil, err
			}
		}
	}

	cmd, err := ctx.CreateCommand(stmt)
	if err != nil {
		return nil, err
	}
	if tx != nil || ctx.InCommitApply || !writesRows(stmt) {
		res, err := cmd.Execute(ctx)
		if tx == nil && ctx.TxManager != nil && catalogWrite && !errors.Is(err, storage.ErrActiveSnapshot) {
			// DDL can fail after modifying the catalog.
			ctx.TxManager.Publish(true)
		}
		return res, err
	}

	if preparer, ok := cmd.(interface {
		PrepareSchema(*ExecutionContext) (bool, error)
	}); ok {
		changed, err := preparer.PrepareSchema(ctx)
		if changed && ctx.TxManager != nil {
			ctx.TxManager.Publish(true)
		}
		if err != nil {
			return nil, err
		}
	}

	original := ctx.Storage
	err = storage.AtomicWrite(original, 0, ctx.Session.GetVariable("synchronous_commit") == "off", ctx.WAL, func(store storage.StorageEngine) error {
		ctx.Storage = store
		defer func() { ctx.Storage = original }()
		var err error
		result, err = cmd.Execute(ctx)
		if cycle := ctx.RLSCycle(); cycle != nil {
			return cycle
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if ctx.TxManager != nil {
		ctx.TxManager.Publish(false)
	}
	return result, nil
}

func writesRows(stmt parser.Statement) bool {
	switch s := stmt.(type) {
	case *parser.TruncateStatement, *parser.InsertStatement, *parser.UpdateStatement, *parser.DeleteStatement, *parser.MergeStatement:
		return true
	case *parser.CopyStatement:
		return s.IsFrom
	default:
		return false
	}
}

func changesCatalog(stmt parser.Statement) bool {
	switch stmt.StatementType() {
	case "SELECT", "SET_OPERATION", "CTE", "EXPLAIN", "HISTORY",
		"BEGIN", "COMMIT", "ROLLBACK", "SAVEPOINT", "ROLLBACK_TO_SAVEPOINT", "RELEASE_SAVEPOINT",
		"EXECUTE", "PREPARE", "DEALLOCATE", "SET_VARIABLE", "KILL", "USE_DATABASE",
		"SHOW_DATABASES", "SHOW_TABLES", "DESCRIBE_TABLE", "SHOW_INDEXES", "SHOW_ENCRYPTION_STATUS",
		"VACUUM", "ANALYZE", "VERIFY_AUDIT_LOG",
		"INSERT", "UPDATE", "DELETE", "MERGE", "COPY", "TRUNCATE":
		return false
	default:
		return true
	}
}
