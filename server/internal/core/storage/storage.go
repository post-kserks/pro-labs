package storage

import (
	"time"

	"vaultdb/internal/core/index"
)

// Value is a single cell value in a row.
// Supported runtime types: int64, float64, string, bool, nil.
type Value interface{}

// Row is a single row in table order.
type Row []Value

// ColumnSchema describes one table column.
type ColumnSchema struct {
	Name          string   `json:"name"`
	Type          string   `json:"type"`
	VarcharLen    int      `json:"varchar_len,omitempty"`
	IsComputed    bool     `json:"is_computed,omitempty"`
	ComputedExpr  string   `json:"computed_expr,omitempty"`
	EnumValues    []string `json:"enum_values,omitempty"`
	NotNull       bool     `json:"not_null,omitempty"`
	PrimaryKey    bool     `json:"primary_key,omitempty"`
	Unique        bool     `json:"unique,omitempty"`
	AutoIncrement bool     `json:"auto_increment,omitempty"`
	Default       *Value   `json:"default,omitempty"`
}

// TableSchema describes a table.
// TableConstraint represents a constraint on a table.
type TableConstraint struct {
	Name            string   `json:"name"`
	Type            string   `json:"type"` // "UNIQUE", "CHECK", "FOREIGN_KEY"
	Columns         []string `json:"columns"`
	Expr            string   `json:"expr,omitempty"`              // for CHECK constraints
	RefTable        string   `json:"ref_table,omitempty"`         // for FOREIGN_KEY
	RefCols         []string `json:"ref_cols,omitempty"`          // for FOREIGN_KEY
	OnDeleteCascade bool     `json:"on_delete_cascade,omitempty"` // for FOREIGN_KEY
}

type TableSchema struct {
	Name        string            `json:"name"`
	Database    string            `json:"database"`
	Columns     []ColumnSchema    `json:"columns"`
	Constraints []TableConstraint `json:"constraints,omitempty"`
	RLSEnabled  bool              `json:"rls_enabled,omitempty"`
	Policies    []RLSPolicy       `json:"policies,omitempty"`
	CreatedAt   time.Time         `json:"created_at"`
	PartitionBy *PartitionSpec    `json:"partition_by,omitempty"`
}

// PartitionSpec describes how a table is partitioned.
type PartitionSpec struct {
	Type       string         `json:"type"`       // "RANGE", "HASH"
	Columns    []string       `json:"columns"`    // partition key columns
	Partitions []PartitionDef `json:"partitions"` // RANGE: explicit partition definitions
	NumParts   int            `json:"num_parts"`  // HASH: number of partitions
}

// PartitionDef defines a single partition.
type PartitionDef struct {
	Name  string      `json:"name"`
	Bound interface{} `json:"bound,omitempty"` // upper bound for RANGE (nil = MAXVALUE)
}

// RLSPolicy stores a row-level security policy for a table.
type RLSPolicy struct {
	Action    string `json:"action,omitempty"`
	Name      string `json:"name"`
	ToUser    string `json:"to_user"`
	UsingExpr string `json:"using_expr"`
}

// TableInfo is lightweight metadata used by clients that browse a database.
type TableInfo struct {
	Name      string
	RowCount  int
	CreatedAt time.Time
}

type VersionedRow struct {
	CreatedTx uint64
	DeletedTx uint64
	Data      Row
}

type TxLogEntry struct {
	TxID      uint64    `json:"tx_id"`
	Timestamp time.Time `json:"timestamp"`
	Op        string    `json:"op"`
	Table     string    `json:"table"`
}

type VacuumStats struct {
	TableName      string
	RowsBefore     int   // rows before vacuum (including all versions)
	RowsAfter      int   // rows after vacuum (only live)
	ReclaimedRows  int   // dead versions removed
	FileSizeBefore int64 // bytes before
	FileSizeAfter  int64 // bytes after
	DurationMs     float64
}

type TableVersionStats struct {
	TotalRows int
	DeadRows  int
}

// ReadOnlyEngine defines read-only database operations.
type ReadOnlyEngine interface {
	DatabaseExists(name string) bool
	ListDatabases() ([]string, error)
	TableExists(dbName, tableName string) bool
	ListTables(dbName string) ([]TableInfo, error)
	GetTableSchema(dbName, tableName string) (*TableSchema, error)
	SelectRows(dbName, tableName string) ([]Row, error)
	SelectRowsVM(dbName, tableName string, predicate func(rawTuple []byte) (bool, error)) ([]Row, error)
	SelectForUpdateVM(dbName, tableName string, predicate func(rawTuple []byte) (bool, error), txID uint64, mode LockMode) ([]Row, error)
	ReleaseRowLocks(txID uint64)
	ReadCurrentRows(dbName, tableName string) ([]Row, error)
	ReadRowsAsOf(dbName, tableName string, txID uint64) ([]Row, error)
	ReadRowsByPositions(dbName, tableName string, positions []int) ([]Row, error)
	CountRows(dbName, tableName string) (int, error)
	TxIDAtTimestamp(dbName, ts string) (uint64, error)
	RowHistory(dbName, tableName string, pkValue interface{}) ([]VersionedRow, error)
	AllRowHistory(dbName, tableName string) ([]VersionedRow, error)
	TableVersionStats(dbName, tableName string) (*TableVersionStats, error)
	TableModifiedSince(db, table string, txID uint64) (bool, error)
	CurrentTxID() uint64
	SchemaVersion() uint64
	ListIndexes(dbName, tableName string) ([]string, error)
	FindIndexForColumn(dbName, tableName, column string) (string, bool)
	GetIndex(dbName, tableName, indexName string) (index.Index, bool)
	IndexLookup(dbName, tableName, column, value string) ([]int, bool)
	IndexRangeLookup(dbName, tableName, column, low, high string) ([]int, bool)
	IndexFTSLookup(dbName, tableName, column, query string) ([]int, bool)
	ReadSampleRows(dbName, tableName string, limit int) ([]Row, error)
}

// WriteEngine defines mutating database operations.
type WriteEngine interface {
	CreateTable(dbName string, schema TableSchema) error
	DropTable(dbName, tableName string) error
	InsertRows(dbName, tableName string, rows []Row) (int, error)
	UpdateRows(dbName, tableName string, indices []int, updates map[string]Value) (int, error)
	UpdateRowsDirect(dbName, tableName string, indices []int, newValues []Row) (int, error)
	UpdateRowsVM(dbName, tableName string, positions []int, matchFn func(rawTuple []byte) (bool, error), updateFn func(Row) (Row, error), validateFn func(indices []int, newRows []Row) error) (int, error)
	DeleteRows(dbName, tableName string, indices []int) (int, error)
	DeleteRowsVM(dbName, tableName string, positions []int, predicate func(rawTuple []byte) (bool, error), preDelete func(indices []int, rows []Row) error) (int, error)

	TruncateTable(dbName, tableName string) error
	Vacuum(dbName, tableName string) (*VacuumStats, error)
	AlterTableAddColumn(dbName, tableName string, col ColumnSchema, defaultVal Value) error
	AlterTableDropColumn(dbName, tableName string, colName string) error
	AlterTableRenameColumn(dbName, tableName, oldName, newName string) error
	SetTableRLS(dbName, tableName string, enabled bool) error
	AddPolicy(dbName, tableName string, policy RLSPolicy) error
	AlterTableRenameTable(dbName, oldName, newName string) error
	CreateIndex(dbName, tableName, indexName, column, indexType string) error
	CreateIndexMulti(dbName, tableName, indexName string, columns []string) error
	CreateIndexUnique(dbName, tableName, indexName, column, indexType string) error
	CreateIndexMultiUnique(dbName, tableName, indexName string, columns []string) error
	DropIndex(dbName, indexName string) error
}

// AdminEngine defines lifecycle and administrative operations.
type AdminEngine interface {
	CreateDatabase(name string) error
	DropDatabase(name string) error
	FinalCheckpoint() error
	Close() error
	DataDir() string
}

// StorageEngine is the full abstraction used by executor.
// It composes ReadOnlyEngine, WriteEngine, and AdminEngine for backward compatibility.
type StorageEngine interface {
	PageEngine() *PageStorageEngine
	SnapshotXID() uint64
	ReadOnlyEngine
	WriteEngine
	AdminEngine
}
