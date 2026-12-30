package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"

	"vaultdb/internal/core/storage/heap"
	"vaultdb/internal/core/storage/page"
	"vaultdb/internal/core/wal"
)

// ── ALTER TABLE RECOVERY ──────────────────────────────────────────────────

// recoverRewrite cleans up an incomplete ALTER TABLE rewrite for a specific table.
// If a .rewrite.tmp directory exists for the given db/table, it means the rewrite
// was interrupted before the atomic rename completed. The original table data is
// still intact, so we simply remove the stale temp directory.
func (e *PageStorageEngine) recoverRewrite(db, table string) error {
	originalPath := e.tablePath(db, table)
	tmpPath := originalPath + ".rewrite.tmp"

	if _, err := os.Stat(tmpPath); os.IsNotExist(err) {
		return nil // No incomplete rewrite
	}

	// Incomplete rewrite found — clean up temp directory
	slog.Warn("recovering from incomplete ALTER TABLE rewrite",
		"db", db, "table", table)
	_ = os.RemoveAll(tmpPath)
	return nil
}

// recoverIncompleteRewrites scans the pagedb root directory for any leftover
// .rewrite.tmp directories and removes them. Called during startup to ensure
// the storage engine is in a consistent state after a crash.
func (e *PageStorageEngine) recoverIncompleteRewrites() {
	dbs, err := os.ReadDir(e.rootDir)
	if err != nil {
		return
	}
	for _, dbEntry := range dbs {
		if !dbEntry.IsDir() {
			continue
		}
		dbName := dbEntry.Name()
		dbDir := filepath.Join(e.rootDir, dbName)
		tables, err := os.ReadDir(dbDir)
		if err != nil {
			continue
		}
		for _, tblEntry := range tables {
			if !tblEntry.IsDir() {
				continue
			}
			name := tblEntry.Name()
			if strings.HasSuffix(name, ".rewrite.tmp") {
				tableName := strings.TrimSuffix(name, ".rewrite.tmp")
				if err := e.recoverRewrite(dbName, tableName); err != nil {
					slog.Error("failed to recover rewrite",
						"db", dbName, "table", tableName, "error", err)
				}
			}
		}
	}
}

// ── ALTER TABLE ───────────────────────────────────────────────────────────

// ErrActiveSnapshot indicates that a layout change would discard retained row versions.
var ErrActiveSnapshot = errors.New("cannot change table row layout while a transaction snapshot is active")

// rewriteTable rewrites all live rows of a table using the transform function
// (used by ADD/DROP COLUMN when row arity changes).
// WAL entries OpRewriteBegin/OpRewriteCommit are emitted before start and after completion.
// A safe approach is used: data is written to a temporary directory,
// then atomically replaces the original.
func (e *PageStorageEngine) rewriteTable(t *pageTable, newSchema *TableSchema, transform func(Row) (Row, error), hooks heapInstallHooks) (retErr error) {
	// SQL holds the publication barrier across this operation and BEGIN, so
	// a new retained snapshot cannot register during the rewrite.
	if snapshots, ok := e.txMgr.(interface{ OldestSnapshotXID() uint64 }); ok && snapshots.OldestSnapshotXID() != math.MaxUint64 {
		return ErrActiveSnapshot
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	db, table := newSchema.Database, newSchema.Name
	if err := e.checkpointLocked(nil); err != nil {
		return err
	}
	// Emit WAL rewrite begin
	if e.wal != nil {
		rewritePayload := wal.WALRewritePayload{DB: db, Table: table}
		if _, err := e.wal.Append(wal.OpRewriteBegin, rewritePayload); err != nil {
			return err
		}
	}

	rows := []Row{}
	err := e.scanTuples(t, func(_ page.PageID, _ *page.Page, _ uint16, _, deletedTx uint64, row Row) (bool, error) {
		if deletedTx == 0 {
			next, err := transform(row)
			if err != nil {
				return true, err
			}
			rows = append(rows, next)
		}
		return false, nil
	})
	if err != nil {
		return err
	}

	// Write new data to a temporary directory first (crash-safe approach)
	originalPath := e.tablePath(db, table)
	tmpPath := originalPath + ".rewrite.tmp"
	if err := os.RemoveAll(tmpPath); err != nil && !os.IsNotExist(err) {
		return err
	}

	hf, err := heap.CreateHeapFile(tmpPath)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, hf.Close(), os.RemoveAll(tmpPath)) }()

	txID := e.nextTxLocked()
	tuples := make([][]byte, 0, len(rows))
	for _, row := range rows {
		tuple, err := encodePageTuple(txID, 0, row)
		if err != nil {
			return err
		}
		tuples = append(tuples, tuple)
	}

	// Create a temporary pageTable for writing
	tmpTable := &pageTable{heap: hf, schema: newSchema, tableID: t.tableID, heapKey: t.heapKey}
	// The shadow is not part of the live heap. Its slots must never be
	// replayed into the original schema after an interrupted rewrite.
	hf.SetTDEEngine(e.tde)
	scratch := &PageStorageEngine{bufPool: NewBufferPool(32), pageLock: NewPageLockManager()}
	if _, err = scratch.appendTuplesLocked(tmpTable, tuples, txID); err == nil {
		err = scratch.bufPool.FlushAll()
	}
	if err == nil {
		err = hf.Sync()
	}
	if err != nil {
		return err
	}
	pages, err := hf.PageCount()
	if err != nil {
		return err
	}
	if err := hf.Close(); err != nil {
		return err
	}

	// Write schema to temp directory
	tmpSchemaPath := filepath.Join(tmpPath, "_schema.json")
	schemaData, err := json.MarshalIndent(rewrittenHeapSchema{TableSchema: *newSchema, MinPages: pages}, "", "  ")
	if err != nil {
		return err
	}
	if err := writeDurableFileWith(tmpSchemaPath, schemaData, hooks.syncRewriteSchema); err != nil {
		return err
	}

	mgr, err := e.rewrittenIndexes(t, newSchema, rows)
	if err != nil {
		return err
	}
	if err := writeIndexDefinitions(filepath.Join(tmpPath, ".indexes.json"), mgr); err != nil {
		return err
	}
	// Reserve the new physical XID before the swap; a crash between the
	// rename and the catalog refresh must not hide the rewritten tuples.
	if err := e.saveCatalogLocked(); err != nil {
		return err
	}
	// Emit WAL rewrite commit BEFORE atomic rename
	if e.wal != nil {
		rewritePayload := wal.WALRewritePayload{DB: db, Table: table}
		if _, err := e.wal.Append(wal.OpRewriteCommit, rewritePayload); err != nil {
			return err
		}
	}

	published, installErr := e.installHeap(t, originalPath, tmpPath, hooks)
	if !published {
		return installErr
	}
	e.indexesMu.Lock()
	e.indexes[db+"/"+table] = mgr
	e.indexesMu.Unlock()
	e.schemas[db+"/"+table] = newSchema
	t.schema = newSchema
	t.invalidatePosDirectory()

	e.catalog.LastModified[db+"/"+table] = txID
	t.lastTxID.Store(txID)
	if installErr != nil {
		return installErr
	}
	return e.saveCatalogLocked()
}

func (e *PageStorageEngine) AlterTableAddColumn(dbName, tableName string, col ColumnSchema, defaultVal Value) error {
	return e.alterTableAddColumn(dbName, tableName, col, defaultVal, heapInstallHooks{})
}

func (e *PageStorageEngine) alterTableAddColumn(dbName, tableName string, col ColumnSchema, defaultVal Value, hooks heapInstallHooks) error {
	e.checkpointMu.Lock()
	defer e.checkpointMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()

	t, err := e.getTableLocked(dbName, tableName, true)
	if err != nil {
		return err
	}
	for _, existing := range t.schema.Columns {
		if strings.EqualFold(existing.Name, col.Name) {
			return fmt.Errorf("column '%s' already exists", col.Name)
		}
	}

	var normalizedDefault Value
	if defaultVal != nil {
		normalizedDefault, err = normalizeValue(defaultVal, col)
		if err != nil {
			return err
		}
		col.Default = &normalizedDefault
	}

	newSchema := *t.schema
	newSchema.Columns = append(append([]ColumnSchema(nil), t.schema.Columns...), col)
	return e.rewriteTable(t, &newSchema, func(row Row) (Row, error) {
		if col.NotNull && normalizedDefault == nil {
			return nil, fmt.Errorf("column %q is NOT NULL and requires a default for existing rows", col.Name)
		}
		return append(append(Row(nil), row...), normalizedDefault), nil
	}, hooks)
}

func (e *PageStorageEngine) AlterTableDropColumn(dbName, tableName string, colName string) error {
	return e.alterTableDropColumn(dbName, tableName, colName, heapInstallHooks{})
}

func (e *PageStorageEngine) alterTableDropColumn(dbName, tableName string, colName string, hooks heapInstallHooks) error {
	e.checkpointMu.Lock()
	defer e.checkpointMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()

	t, err := e.getTableLocked(dbName, tableName, true)
	if err != nil {
		return err
	}
	drop := -1
	for i, existing := range t.schema.Columns {
		if strings.EqualFold(existing.Name, colName) {
			drop = i
			break
		}
	}
	if drop < 0 {
		return fmt.Errorf("column '%s' does not exist", colName)
	}

	newSchema := *t.schema
	newSchema.Columns = append([]ColumnSchema(nil), t.schema.Columns...)
	newSchema.Columns = append(newSchema.Columns[:drop], newSchema.Columns[drop+1:]...)
	return e.rewriteTable(t, &newSchema, func(row Row) (Row, error) {
		out := append(Row(nil), row...)
		if drop < len(out) {
			out = append(out[:drop], out[drop+1:]...)
		}
		return out, nil
	}, hooks)
}

func (e *PageStorageEngine) AlterTableRenameColumn(dbName, tableName, oldName, newName string) error {
	return e.alterTableRenameColumn(dbName, tableName, oldName, newName, heapInstallHooks{})
}

func (e *PageStorageEngine) alterTableRenameColumn(dbName, tableName, oldName, newName string, hooks heapInstallHooks) error {
	e.checkpointMu.Lock()
	defer e.checkpointMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()

	t, err := e.getTableLocked(dbName, tableName, true)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	colIdx := -1
	for i, col := range t.schema.Columns {
		if strings.EqualFold(col.Name, oldName) {
			colIdx = i
			break
		}
	}
	if colIdx == -1 {
		return fmt.Errorf("column '%s' does not exist", oldName)
	}
	if strings.TrimSpace(newName) == "" {
		return fmt.Errorf("new column name is empty")
	}
	for i, col := range t.schema.Columns {
		if i != colIdx && strings.EqualFold(col.Name, newName) {
			return fmt.Errorf("column '%s' already exists", newName)
		}
	}
	if t.schema.Columns[colIdx].Name == newName {
		return nil
	}

	newSchema := *t.schema
	newSchema.Columns = append([]ColumnSchema(nil), t.schema.Columns...)
	newSchema.Columns[colIdx].Name = newName
	rename := func(columns []string) []string {
		columns = append([]string(nil), columns...)
		for i, col := range columns {
			if strings.EqualFold(col, oldName) {
				columns[i] = newName
			}
		}
		return columns
	}
	newSchema.Constraints = append([]TableConstraint(nil), t.schema.Constraints...)
	for i := range newSchema.Constraints {
		constraint := &newSchema.Constraints[i]
		constraint.Columns = rename(constraint.Columns)
		if strings.EqualFold(constraint.RefTable, tableName) {
			constraint.RefCols = rename(constraint.RefCols)
		}
	}

	key := dbName + "/" + tableName
	e.indexesMu.Lock()
	defer e.indexesMu.Unlock()
	mgr, err := e.renamedColumnIndexes(t, &newSchema, rename)
	if err != nil {
		return err
	}

	published, err := e.publishTableMetadata(t, &newSchema, func(path string) error {
		if mgr == nil {
			return nil
		}
		return writeIndexDefinitions(path, mgr)
	}, hooks)
	if published {
		if mgr == nil {
			delete(e.indexes, key)
		} else {
			e.indexes[key] = mgr
		}
	}
	return err
}

// AlterTableAddConstraint validates a CHECK or foreign key under the writer
// barrier, then atomically publishes the new table metadata.
func (e *PageStorageEngine) AlterTableAddConstraint(dbName, tableName string, constraint TableConstraint, validate func(*TableSchema, []Row, *TableSchema, []Row) error) error {
	return e.alterTableAddConstraint(dbName, tableName, constraint, validate, heapInstallHooks{})
}

func (e *PageStorageEngine) alterTableAddConstraint(dbName, tableName string, constraint TableConstraint, validate func(*TableSchema, []Row, *TableSchema, []Row) error, hooks heapInstallHooks) error {
	if validate == nil || (constraint.Type != "CHECK" && constraint.Type != "FOREIGN_KEY") {
		return fmt.Errorf("unsupported ALTER TABLE constraint type %q", constraint.Type)
	}
	e.checkpointMu.Lock()
	defer e.checkpointMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()

	t, err := e.getTableLocked(dbName, tableName, true)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.schema.PartitionBy != nil {
		return fmt.Errorf("ADD CONSTRAINT on a partitioned table is unsupported")
	}
	for _, existing := range t.schema.Constraints {
		if strings.EqualFold(existing.Name, constraint.Name) {
			return fmt.Errorf("constraint %q already exists", constraint.Name)
		}
	}

	rows, err := e.indexRows(t)
	if err != nil {
		return err
	}
	var refSchema *TableSchema
	var refRows []Row
	if constraint.Type == "FOREIGN_KEY" {
		if strings.EqualFold(constraint.RefTable, tableName) {
			constraint.RefTable = tableName
			refSchema, refRows = t.schema, rows
		} else {
			ref, err := e.getTableLocked(dbName, constraint.RefTable, true)
			if err != nil {
				return fmt.Errorf("foreign key constraint %q: %w", constraint.Name, err)
			}
			ref.mu.RLock()
			defer ref.mu.RUnlock()
			if ref.schema.PartitionBy != nil {
				return fmt.Errorf("foreign keys to partitioned tables are unsupported")
			}
			refSchema = ref.schema
			refRows, err = e.indexRows(ref)
			if err != nil {
				return err
			}
		}
	}
	if err := validate(t.schema, rows, refSchema, refRows); err != nil {
		return err
	}

	newSchema := *t.schema
	newSchema.Constraints = append(append([]TableConstraint(nil), t.schema.Constraints...), constraint)
	e.indexesMu.Lock()
	defer e.indexesMu.Unlock()
	_, err = e.publishTableMetadata(t, &newSchema, func(path string) error {
		data, err := os.ReadFile(e.indexMetadataPath(dbName, tableName))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		return writeDurableFile(path, data)
	}, hooks)
	return err
}

// publishTableMetadata stages metadata and the unchanged heap, then swaps
// directories under the checkpoint, catalog, table, and index locks.
func (e *PageStorageEngine) publishTableMetadata(t *pageTable, schema *TableSchema, writeIndexes func(string) error, hooks heapInstallHooks) (published bool, retErr error) {
	// Flush the old schema's WAL records before publishing its replacement.
	// The row layout is unchanged, so the existing heap segments can be
	// reused and all physical row versions retain their original XIDs.
	if err := e.checkpointLocked(nil); err != nil {
		return false, err
	}
	live := e.tablePath(schema.Database, schema.Name)
	shadow := live + ".rewrite.tmp"
	entries, err := os.ReadDir(live)
	if err != nil {
		return false, err
	}
	if err := os.Mkdir(shadow, 0700); err != nil {
		return false, err
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(shadow)) }()

	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".heap") {
			src, dst := filepath.Join(live, entry.Name()), filepath.Join(shadow, entry.Name())
			if err := os.Link(src, dst); err != nil {
				// Filesystems without hard links can use an identical synced copy.
				if err := func() (err error) {
					in, err := os.Open(src)
					if err != nil {
						return err
					}
					defer in.Close()
					out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
					if err != nil {
						return err
					}
					defer func() { err = errors.Join(err, out.Close()) }()
					if _, err := io.Copy(out, in); err != nil {
						return err
					}
					return out.Sync()
				}(); err != nil {
					return false, fmt.Errorf("stage heap segment %s: %w", entry.Name(), err)
				}
			}
		}
	}

	schemaData, err := json.MarshalIndent(schema, "", "  ")
	if err != nil {
		return false, err
	}
	if err := writeDurableFile(filepath.Join(shadow, "_schema.json"), schemaData); err != nil {
		return false, err
	}
	if err := writeIndexes(filepath.Join(shadow, ".indexes.json")); err != nil {
		return false, err
	}
	published, installErr := e.installHeap(t, live, shadow, hooks)
	if !published {
		return false, installErr
	}
	t.schema = schema
	e.schemas[schema.Database+"/"+schema.Name] = schema
	e.catalogDirty = true
	return true, installErr
}

func (e *PageStorageEngine) AlterTableRenameTable(dbName, oldName, newName string) error {
	for _, name := range []string{dbName, oldName, newName} {
		if err := validateObjectName(name); err != nil {
			return err
		}
	}
	e.checkpointMu.Lock()
	defer e.checkpointMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()

	oldKey := dbName + "/" + oldName
	newKey := dbName + "/" + newName
	if _, err := os.Stat(e.tablePath(dbName, newName)); err == nil {
		return fmt.Errorf("table '%s' already exists", newName)
	} else if !os.IsNotExist(err) {
		return err
	}
	old, err := e.getTableLocked(dbName, oldName, true)
	if err != nil {
		return err
	}
	old.mu.Lock()
	defer old.mu.Unlock()
	if err := e.checkpointLocked(nil); err != nil {
		return err
	}
	e.bufPool.invalidateHeap(old.tableID, old.heapKey, true)
	if err := old.heap.Close(); err != nil {
		return err
	}
	delete(e.tables, oldKey)
	delete(e.schemas, oldKey)
	if err := os.Rename(e.tablePath(dbName, oldName), e.tablePath(dbName, newName)); err != nil {
		return err
	}
	e.indexesMu.Lock()
	if mgr, ok := e.indexes[oldKey]; ok {
		e.indexes[newKey] = mgr
		delete(e.indexes, oldKey)
	}
	e.indexesMu.Unlock()
	t, err := e.getTableLocked(dbName, newName, true)
	if err != nil {
		return err
	}
	if err := e.writeSchemaLocked(dbName, newName, t.schema); err != nil {
		return err
	}
	t.rowCount.Store(old.rowCount.Load())
	t.lastTxID.Store(old.lastTxID.Load())
	e.catalog.LastModified[newKey] = e.catalog.LastModified[oldKey]
	e.catalog.RowCounts[newKey] = e.catalog.RowCounts[oldKey]
	delete(e.catalog.LastModified, oldKey)
	delete(e.catalog.RowCounts, oldKey)
	return e.saveCatalogLocked()
}

func (e *PageStorageEngine) SetTableRLS(dbName, tableName string, enabled bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.getTableLocked(dbName, tableName, true)
	if err != nil {
		return err
	}
	t.schema.RLSEnabled = enabled
	return e.writeSchemaLocked(dbName, tableName, t.schema)
}

func (e *PageStorageEngine) AddPolicy(dbName, tableName string, policy RLSPolicy) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.getTableLocked(dbName, tableName, true)
	if err != nil {
		return err
	}
	t.schema.Policies = append(t.schema.Policies, policy)
	return e.writeSchemaLocked(dbName, tableName, t.schema)
}
