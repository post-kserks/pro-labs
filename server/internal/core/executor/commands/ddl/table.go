package ddl

// DDL commands for table and index operations.

import (
	"encoding/json"
	"fmt"
	"time"

	"vaultdb/internal/core/executor/types"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
)

type CreateTableCommand struct {
	stmt *parser.CreateTableStatement
}

func init() {
	types.RegisterCommand("CREATE_TABLE", func(stmt parser.Statement) types.Command {
		return &CreateTableCommand{stmt: stmt.(*parser.CreateTableStatement)}
	})
}

func (c *CreateTableCommand) Execute(ctx *types.ExecutionContext) (*types.Result, error) {
	dbName, err := types.RequireCurrentDB(ctx)
	if err != nil {
		return nil, err
	}

	if _, err := sanitizeObjectName(c.stmt.TableName); err != nil {
		return nil, fmt.Errorf("create table: %w", err)
	}

	// IF NOT EXISTS: skip silently if table already exists
	if c.stmt.IfNotExists && ctx.Storage.TableExists(dbName, c.stmt.TableName) {
		return &types.Result{Type: "message", Message: fmt.Sprintf("Table '%s' already exists, skipping.", c.stmt.TableName)}, nil
	}

	columns := make([]storage.ColumnSchema, 0, len(c.stmt.Columns))
	for _, column := range c.stmt.Columns {
		col := storage.ColumnSchema{
			Name:          column.Name,
			Type:          column.DataType,
			VarcharLen:    column.VarcharLen,
			IsComputed:    column.Computed != nil,
			ComputedExpr:  parser.FormatExpression(column.Computed),
			PrimaryKey:    column.PrimaryKey,
			NotNull:       column.NotNull,
			Unique:        column.Unique,
			EnumValues:    column.EnumValues,
			AutoIncrement: column.AutoIncrement,
		}
		if column.Default != nil {
			val, err := types.EvalOperand(column.Default, nil, nil, ctx)
			if err != nil {
				return nil, fmt.Errorf("evaluating default for column '%s': %w", column.Name, err)
			}
			converted, err := types.NormalizeForColumn(val, col)
			if err != nil {
				return nil, fmt.Errorf("normalizing default for column '%s': %w", column.Name, err)
			}
			col.Default = &converted
		}
		columns = append(columns, col)
	}

	schema := storage.TableSchema{
		Name:     c.stmt.TableName,
		Database: dbName,
		Columns:  columns,
	}

	// Convert parser PartitionSpec to storage PartitionSpec
	if c.stmt.PartitionBy != nil {
		storageSpec := &storage.PartitionSpec{
			Type:     c.stmt.PartitionBy.Type,
			Columns:  c.stmt.PartitionBy.Columns,
			NumParts: c.stmt.PartitionBy.NumParts,
		}
		for _, pd := range c.stmt.PartitionBy.Partitions {
			storageSpec.Partitions = append(storageSpec.Partitions, storage.PartitionDef{
				Name:  pd.Name,
				Bound: pd.Bound,
			})
		}
		schema.PartitionBy = storageSpec
	}

	if err := bindTableConstraints(ctx.Storage, &schema, c.stmt.Constraints); err != nil {
		return nil, err
	}

	if err := ctx.Storage.CreateTable(dbName, schema); err != nil {
		return nil, err
	}

	// Auto-create FTS indexes for FULLTEXT columns
	if len(c.stmt.FullTextColumns) > 0 {
		for _, col := range c.stmt.FullTextColumns {
			indexName := "fts_" + c.stmt.TableName + "_" + col
			if err := ctx.Storage.CreateIndex(dbName, c.stmt.TableName, indexName, col, "GIN"); err != nil {
				return nil, fmt.Errorf("create fulltext index for column '%s': %w", col, err)
			}
		}
	}
	// Also collect inline FULLTEXT column constraints
	for _, col := range c.stmt.Columns {
		if col.FullText {
			indexName := "fts_" + c.stmt.TableName + "_" + col.Name
			if err := ctx.Storage.CreateIndex(dbName, c.stmt.TableName, indexName, col.Name, "GIN"); err != nil {
				return nil, fmt.Errorf("create fulltext index for column '%s': %w", col.Name, err)
			}
		}
	}

	// If partitioned, create physical partition tables
	if schema.PartitionBy != nil {
		pt := storage.NewPartitionedTable(&schema)
		for _, part := range pt.Partitions {
			partSchema := storage.TableSchema{
				Name:     part.TableName,
				Database: dbName,
				Columns:  columns,
			}
			if err := ctx.Storage.CreateTable(dbName, partSchema); err != nil {
				return nil, fmt.Errorf("create partition '%s': %w", part.Name, err)
			}
		}
	}

	if ctx.Session.IsInTx() {
		if tx := ctx.Session.GetActiveTx(); tx != nil {
			// Save the old schema for DROP_TABLE, but for CREATE_TABLE we don't need OldSchema
			ctx.TxManager.AddOp(tx, txmanager.PendingOp{
				Type:  "CREATE_TABLE",
				DB:    dbName,
				Table: c.stmt.TableName,
				Payload: txmanager.DDLUndoOp{
					Type:      txmanager.OpCreateTable,
					DBName:    dbName,
					TableName: c.stmt.TableName,
				},
			})
		}
	}

	if ctx.Session.GetAuditLog() != nil {
		ctx.Session.GetAuditLog().LogDDL("CREATE TABLE", dbName, c.stmt.TableName, fmt.Sprintf("columns=%d", len(columns)))
	}
	if ctx.Session.GetAuditTable() != nil {
		ctx.Session.LogAudit("session", "CREATE TABLE", dbName+"."+c.stmt.TableName, fmt.Sprintf("columns=%d", len(columns)))
	}
	return &types.Result{Type: "message", Message: fmt.Sprintf("Table '%s' created successfully.", c.stmt.TableName)}, nil
}

type DropTableCommand struct {
	stmt *parser.DropTableStatement
}

func init() {
	types.RegisterCommand("DROP_TABLE", func(stmt parser.Statement) types.Command {
		return &DropTableCommand{stmt: stmt.(*parser.DropTableStatement)}
	})
}

func (c *DropTableCommand) Execute(ctx *types.ExecutionContext) (*types.Result, error) {
	dbName, err := types.RequireCurrentDB(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := sanitizeObjectName(c.stmt.TableName); err != nil {
		return nil, fmt.Errorf("drop table: %w", err)
	}

	// IF EXISTS: skip silently if table doesn't exist
	if c.stmt.IfExists && !ctx.Storage.TableExists(dbName, c.stmt.TableName) {
		return &types.Result{Type: "message", Message: fmt.Sprintf("Table '%s' does not exist, skipping.", c.stmt.TableName)}, nil
	}

	if err := types.CheckReferencedTable(ctx.Storage, dbName, c.stmt.TableName, "", true); err != nil {
		return nil, err
	}
	var oldSchema []byte
	if ctx.Session.IsInTx() {
		if schema, err := ctx.Storage.GetTableSchema(dbName, c.stmt.TableName); err == nil {
			if b, err := json.Marshal(schema); err == nil {
				oldSchema = b
			}
		}
	}

	ctx.Session.InvalidatePlanCache(c.stmt.TableName)
	ctx.Session.InvalidateResultCache(c.stmt.TableName)
	if err := ctx.Storage.DropTable(dbName, c.stmt.TableName); err != nil {
		return nil, err
	}

	if ctx.Session.IsInTx() {
		if tx := ctx.Session.GetActiveTx(); tx != nil {
			ctx.TxManager.AddOp(tx, txmanager.PendingOp{
				Type:  "DROP_TABLE",
				DB:    dbName,
				Table: c.stmt.TableName,
				Payload: txmanager.DDLUndoOp{
					Type:      txmanager.OpDropTable,
					DBName:    dbName,
					TableName: c.stmt.TableName,
					OldSchema: oldSchema,
				},
			})
		}
	}

	if ctx.Session.GetAuditLog() != nil {
		ctx.Session.GetAuditLog().LogDDL("DROP TABLE", dbName, c.stmt.TableName, "")
	}
	if ctx.Session.GetAuditTable() != nil {
		ctx.Session.LogAudit("session", "DROP TABLE", dbName+"."+c.stmt.TableName, "")
	}
	return &types.Result{Type: "message", Message: fmt.Sprintf("Table '%s' dropped successfully.", c.stmt.TableName)}, nil
}

type AlterTableCommand struct {
	stmt *parser.AlterTableStatement
}

func init() {
	types.RegisterCommand("ALTER_TABLE", func(stmt parser.Statement) types.Command {
		return &AlterTableCommand{stmt: stmt.(*parser.AlterTableStatement)}
	})
}

func (c *AlterTableCommand) Execute(ctx *types.ExecutionContext) (*types.Result, error) {
	dbName, err := types.RequireCurrentDB(ctx)
	if err != nil {
		return nil, err
	}

	if !ctx.Storage.TableExists(dbName, c.stmt.TableName) {
		return nil, fmt.Errorf("table '%s' does not exist", c.stmt.TableName)
	}

	ctx.Session.InvalidatePlanCache(c.stmt.TableName)
	ctx.Session.InvalidateResultCache(c.stmt.TableName)

	switch action := c.stmt.Action.(type) {
	case *parser.AlterAddColumn:
		if action.Column.Reference != nil || action.Column.PrimaryKey || action.Column.Unique {
			return nil, fmt.Errorf("ADD COLUMN with key constraints is unsupported")
		}
		col := storage.ColumnSchema{
			Name:         action.Column.Name,
			Type:         action.Column.DataType,
			VarcharLen:   action.Column.VarcharLen,
			NotNull:      action.Column.NotNull,
			EnumValues:   action.Column.EnumValues,
			IsComputed:   action.Column.Computed != nil,
			ComputedExpr: parser.FormatExpression(action.Column.Computed),
		}
		var defaultVal interface{}
		if action.Column.Default != nil {
			defaultVal, err = types.EvalOperand(action.Column.Default, nil, nil, ctx)
			if err != nil {
				return nil, fmt.Errorf("evaluating default value: %w", err)
			}
		}
		if err := ctx.Storage.AlterTableAddColumn(dbName, c.stmt.TableName, col, defaultVal); err != nil {
			return nil, err
		}
		if ctx.Session.GetAuditLog() != nil {
			ctx.Session.GetAuditLog().LogDDL("ALTER TABLE ADD COLUMN", dbName, c.stmt.TableName, fmt.Sprintf("column=%s", col.Name))
		}
		if ctx.Session.GetAuditTable() != nil {
			ctx.Session.LogAudit("session", "ALTER TABLE ADD COLUMN", dbName+"."+c.stmt.TableName, fmt.Sprintf("column=%s", col.Name))
		}
		return &types.Result{Type: "message", Message: fmt.Sprintf("Column '%s' added to table '%s'.", col.Name, c.stmt.TableName)}, nil

	case *parser.AlterDropColumn:
		if err := checkColumnDependencies(ctx.Storage, dbName, c.stmt.TableName, action.ColumnName, false); err != nil {
			return nil, err
		}
		if err := ctx.Storage.AlterTableDropColumn(dbName, c.stmt.TableName, action.ColumnName); err != nil {
			return nil, err
		}
		if ctx.Session.GetAuditLog() != nil {
			ctx.Session.GetAuditLog().LogDDL("ALTER TABLE DROP COLUMN", dbName, c.stmt.TableName, fmt.Sprintf("column=%s", action.ColumnName))
		}
		if ctx.Session.GetAuditTable() != nil {
			ctx.Session.LogAudit("session", "ALTER TABLE DROP COLUMN", dbName+"."+c.stmt.TableName, fmt.Sprintf("column=%s", action.ColumnName))
		}
		return &types.Result{Type: "message", Message: fmt.Sprintf("Column '%s' dropped from table '%s'.", action.ColumnName, c.stmt.TableName)}, nil

	case *parser.AlterRenameColumn:
		if err := checkColumnDependencies(ctx.Storage, dbName, c.stmt.TableName, action.OldName, true); err != nil {
			return nil, err
		}
		if err := ctx.Storage.AlterTableRenameColumn(dbName, c.stmt.TableName, action.OldName, action.NewName); err != nil {
			return nil, err
		}
		if ctx.Session.GetAuditLog() != nil {
			ctx.Session.GetAuditLog().LogDDL("ALTER TABLE RENAME COLUMN", dbName, c.stmt.TableName, fmt.Sprintf("from=%s to=%s", action.OldName, action.NewName))
		}
		if ctx.Session.GetAuditTable() != nil {
			ctx.Session.LogAudit("session", "ALTER TABLE RENAME COLUMN", dbName+"."+c.stmt.TableName, fmt.Sprintf("from=%s to=%s", action.OldName, action.NewName))
		}
		return &types.Result{Type: "message", Message: fmt.Sprintf("Column '%s' renamed to '%s' in table '%s'.", action.OldName, action.NewName, c.stmt.TableName)}, nil

	case *parser.AlterRenameTable:
		if err := types.CheckReferencedTable(ctx.Storage, dbName, c.stmt.TableName, "", false); err != nil {
			return nil, err
		}
		if err := ctx.Storage.AlterTableRenameTable(dbName, c.stmt.TableName, action.NewName); err != nil {
			return nil, err
		}
		if ctx.Session.GetAuditLog() != nil {
			ctx.Session.GetAuditLog().LogDDL("ALTER TABLE RENAME", dbName, c.stmt.TableName, fmt.Sprintf("to=%s", action.NewName))
		}
		if ctx.Session.GetAuditTable() != nil {
			ctx.Session.LogAudit("session", "ALTER TABLE RENAME", dbName+"."+c.stmt.TableName, fmt.Sprintf("to=%s", action.NewName))
		}
		return &types.Result{Type: "message", Message: fmt.Sprintf("Table '%s' renamed to '%s'.", c.stmt.TableName, action.NewName)}, nil

	case *parser.AlterAddConstraint:
		if action.Type == "UNIQUE" {
			err := types.MutateUnderTableLock(ctx, dbName, c.stmt.TableName, func() error {
				if len(action.Columns) == 1 {
					return ctx.Storage.CreateIndexUnique(dbName, c.stmt.TableName, action.Name, action.Columns[0], "")
				}
				return ctx.Storage.CreateIndexMultiUnique(dbName, c.stmt.TableName, action.Name, action.Columns)
			})
			if err != nil {
				return nil, err
			}
		} else if action.Type == "CHECK" || action.Type == "FOREIGN_KEY" {
			engine := ctx.Storage.PageEngine()
			if engine == nil {
				return nil, fmt.Errorf("ADD CONSTRAINT %s is unsupported by this storage engine", action.Type)
			}
			constraint := storage.TableConstraint{
				Name:            action.Name,
				Type:            action.Type,
				Columns:         append([]string(nil), action.Columns...),
				Expr:            action.CheckExpr,
				RefTable:        action.RefTable,
				RefCols:         append([]string(nil), action.RefCols...),
				OnDeleteCascade: action.OnDeleteCascade,
			}
			if constraint.Type == "FOREIGN_KEY" {
				ref, err := ctx.Storage.GetTableSchema(dbName, constraint.RefTable)
				if err != nil {
					return nil, err
				}
				if err := requireReferenceKey(ctx.Storage, ref, constraint.RefCols, false, ""); err != nil {
					return nil, err
				}
			}
			err := engine.AlterTableAddConstraint(dbName, c.stmt.TableName, constraint, func(schema *storage.TableSchema, rows []storage.Row, refSchema *storage.TableSchema, refRows []storage.Row) error {
				if constraint.Type == "CHECK" {
					return validateAddedCheck(constraint, schema, rows)
				}
				if _, err := distinctConstraintColumns(schema, constraint.Columns, constraint.Name); err != nil {
					return err
				}
				return types.ValidateForeignKeyRows(constraint, schema, rows, refSchema, refRows)
			})
			if err != nil {
				return nil, err
			}
		} else {
			return nil, fmt.Errorf("unsupported ALTER TABLE constraint type %q", action.Type)
		}

		if ctx.Session.GetAuditLog() != nil {
			ctx.Session.GetAuditLog().LogDDL("ALTER TABLE ADD CONSTRAINT", dbName, c.stmt.TableName, fmt.Sprintf("constraint=%s", action.Name))
		}
		if ctx.Session.GetAuditTable() != nil {
			ctx.Session.LogAudit("session", "ALTER TABLE ADD CONSTRAINT", dbName+"."+c.stmt.TableName, fmt.Sprintf("constraint=%s", action.Name))
		}
		return &types.Result{Type: "message", Message: fmt.Sprintf("Constraint '%s' added to table '%s'.", action.Name, c.stmt.TableName)}, nil

	default:
		return nil, fmt.Errorf("unsupported ALTER TABLE action: %T", action)
	}
}

type ShowTablesCommand struct {
	stmt *parser.ShowTablesStatement
}

func init() {
	types.RegisterCommand("SHOW_TABLES", func(stmt parser.Statement) types.Command {
		return &ShowTablesCommand{stmt: stmt.(*parser.ShowTablesStatement)}
	})
}

func (c *ShowTablesCommand) Execute(ctx *types.ExecutionContext) (*types.Result, error) {
	dbName, err := types.ResolveDatabase(ctx, c.stmt.DatabaseName)
	if err != nil {
		return nil, err
	}

	tables, err := ctx.Storage.ListTables(dbName)
	if err != nil {
		return nil, err
	}

	rows := make([][]string, 0, len(tables))
	for _, table := range tables {
		if table.Name == types.SystemTableName {
			continue
		}
		rows = append(rows, []string{table.Name, fmt.Sprintf("%d", table.RowCount)})
	}
	return &types.Result{Type: "rows", Columns: []string{"table", "rows"}, Rows: rows}, nil
}

type DescribeTableCommand struct {
	stmt *parser.DescribeTableStatement
}

func init() {
	types.RegisterCommand("DESCRIBE_TABLE", func(stmt parser.Statement) types.Command {
		return &DescribeTableCommand{stmt: stmt.(*parser.DescribeTableStatement)}
	})
}

func (c *DescribeTableCommand) Execute(ctx *types.ExecutionContext) (*types.Result, error) {
	dbName, err := types.ResolveDatabase(ctx, c.stmt.DatabaseName)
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

	createdAt := ""
	if !schema.CreatedAt.IsZero() {
		createdAt = schema.CreatedAt.Format(time.RFC3339)
	}
	rows := make([][]string, 0, len(schema.Columns))
	for _, column := range schema.Columns {
		nullable := "YES"
		if column.NotNull {
			nullable = "NO"
		}
		rows = append(rows, []string{
			column.Name,
			types.FormatColumnType(column),
			nullable,
			createdAt,
		})
	}
	return &types.Result{
		Type:    "rows",
		Columns: []string{"column", "type", "nullable", "created_at"},
		Rows:    rows,
	}, nil
}

type ShowIndexesCommand struct {
	stmt *parser.ShowIndexesStatement
}

func init() {
	types.RegisterCommand("SHOW_INDEXES", func(stmt parser.Statement) types.Command {
		return &ShowIndexesCommand{stmt: stmt.(*parser.ShowIndexesStatement)}
	})
}

func (c *ShowIndexesCommand) Execute(ctx *types.ExecutionContext) (*types.Result, error) {
	dbName, err := types.RequireCurrentDB(ctx)
	if err != nil {
		return nil, err
	}
	names, err := ctx.Storage.ListIndexes(dbName, c.stmt.TableName)
	if err != nil {
		return nil, err
	}
	resRows := make([][]string, len(names))
	for i, name := range names {
		resRows[i] = []string{name}
	}
	return &types.Result{Type: "rows", Columns: []string{"index"}, Rows: resRows}, nil
}

type CreateIndexCommand struct {
	stmt *parser.CreateIndexStatement
}

func init() {
	types.RegisterCommand("CREATE_INDEX", func(stmt parser.Statement) types.Command {
		return &CreateIndexCommand{stmt: stmt.(*parser.CreateIndexStatement)}
	})
}

func (c *CreateIndexCommand) Execute(ctx *types.ExecutionContext) (*types.Result, error) {
	dbName, err := types.RequireCurrentDB(ctx)
	if err != nil {
		return nil, err
	}

	var result *types.Result
	err = types.MutateUnderTableLock(ctx, dbName, c.stmt.TableName, func() error {
		var err error
		result, err = c.createIndex(ctx, dbName)
		return err
	})
	return result, err
}

func (c *CreateIndexCommand) createIndex(ctx *types.ExecutionContext, dbName string) (*types.Result, error) {
	var err error

	if len(c.stmt.Columns) > 1 {
		if c.stmt.Unique {
			err = ctx.Storage.CreateIndexMultiUnique(dbName, c.stmt.TableName, c.stmt.IndexName, c.stmt.Columns)
		} else {
			err = ctx.Storage.CreateIndexMulti(dbName, c.stmt.TableName, c.stmt.IndexName, c.stmt.Columns)
		}
		if err != nil {
			return nil, err
		}
		if ctx.Session.GetAuditLog() != nil {
			ctx.Session.GetAuditLog().LogDDL("CREATE INDEX", dbName, c.stmt.IndexName, fmt.Sprintf("table=%s columns=%v", c.stmt.TableName, c.stmt.Columns))
		}
		if ctx.Session.GetAuditTable() != nil {
			ctx.Session.LogAudit("session", "CREATE INDEX", dbName+"."+c.stmt.IndexName, fmt.Sprintf("table=%s columns=%v", c.stmt.TableName, c.stmt.Columns))
		}
		return &types.Result{Type: "message", Message: fmt.Sprintf("Multi-column index '%s' created successfully.", c.stmt.IndexName)}, nil
	}

	column := c.stmt.Column
	if column == "" && len(c.stmt.Columns) == 1 {
		column = c.stmt.Columns[0]
	}
	if c.stmt.Unique {
		err = ctx.Storage.CreateIndexUnique(dbName, c.stmt.TableName, c.stmt.IndexName, column, c.stmt.IndexType)
	} else {
		err = ctx.Storage.CreateIndex(dbName, c.stmt.TableName, c.stmt.IndexName, column, c.stmt.IndexType)
	}
	if err != nil {
		return nil, err
	}
	if ctx.Session.GetAuditLog() != nil {
		ctx.Session.GetAuditLog().LogDDL("CREATE INDEX", dbName, c.stmt.IndexName, fmt.Sprintf("table=%s column=%s", c.stmt.TableName, column))
	}
	if ctx.Session.GetAuditTable() != nil {
		ctx.Session.LogAudit("session", "CREATE INDEX", dbName+"."+c.stmt.IndexName, fmt.Sprintf("table=%s column=%s", c.stmt.TableName, column))
	}
	return &types.Result{Type: "message", Message: fmt.Sprintf("Index '%s' created successfully.", c.stmt.IndexName)}, nil
}

type DropIndexCommand struct {
	stmt *parser.DropIndexStatement
}

func init() {
	types.RegisterCommand("DROP_INDEX", func(stmt parser.Statement) types.Command {
		return &DropIndexCommand{stmt: stmt.(*parser.DropIndexStatement)}
	})
}

func (c *DropIndexCommand) Execute(ctx *types.ExecutionContext) (*types.Result, error) {
	dbName, err := types.RequireCurrentDB(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkIndexDependencies(ctx.Storage, dbName, c.stmt.IndexName); err != nil {
		return nil, err
	}
	if err := ctx.Storage.DropIndex(dbName, c.stmt.IndexName); err != nil {
		return nil, err
	}
	if ctx.Session.GetAuditLog() != nil {
		ctx.Session.GetAuditLog().LogDDL("DROP INDEX", dbName, c.stmt.IndexName, "")
	}
	if ctx.Session.GetAuditTable() != nil {
		ctx.Session.LogAudit("session", "DROP INDEX", dbName+"."+c.stmt.IndexName, "")
	}
	return &types.Result{Type: "message", Message: fmt.Sprintf("Index '%s' dropped successfully.", c.stmt.IndexName)}, nil
}
