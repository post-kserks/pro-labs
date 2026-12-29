package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"vaultdb/internal/core/storage/heap"
	"vaultdb/internal/core/storage/page"
	"vaultdb/internal/core/wal"
)

func (e *PageStorageEngine) Vacuum(dbName, tableName string) (*VacuumStats, error) {
	return e.vacuum(dbName, tableName, heapInstallHooks{})
}

func (e *PageStorageEngine) vacuum(dbName, tableName string, hooks heapInstallHooks) (*VacuumStats, error) {
	// A compacted page has different slot numbers. Retire the old physical
	// WAL before moving tuples and exclude writers throughout the swap.
	e.checkpointMu.Lock()
	defer e.checkpointMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.getTableLocked(dbName, tableName, true)
	if err != nil {
		return nil, err
	}
	// Drain existing scans before flushing. A reader may still pin a dirty
	// page after releasing the catalog lock.
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := e.checkpointLocked(nil); err != nil {
		return nil, err
	}
	sizeBefore := e.tableSizeLocked(dbName, tableName)
	t.invalidatePosDirectory()

	start := time.Now()

	// Write start vacuum to WAL
	if e.wal != nil {
		vacuumPayload := wal.WALVacuumPayload{
			DB:    dbName,
			Table: tableName,
		}
		if _, err := e.wal.Append(wal.OpVacuumBegin, vacuumPayload); err != nil {
			return nil, fmt.Errorf("vacuum: wal begin: %w", err)
		}
	}

	// Create shadow file for the new table version
	shadowPath := e.tablePath(dbName, tableName) + ".vacuum"
	shadowHF, err := heap.CreateHeapFile(shadowPath)
	if err != nil {
		return nil, fmt.Errorf("vacuum: create shadow file: %w", err)
	}
	defer os.RemoveAll(shadowPath)
	defer shadowHF.Close()
	shadowHF.SetTDEEngine(e.tde)
	schema, err := os.ReadFile(e.schemaPathFor(dbName, tableName))
	if err != nil {
		return nil, err
	}
	if err := writeDurableFile(filepath.Join(shadowPath, "_schema.json"), schema); err != nil {
		return nil, err
	}

	total, err := t.heap.PageCount()
	if err != nil {
		return nil, err
	}

	horizon := uint64(0)
	if e.txMgr != nil {
		horizon = e.txMgr.OldestActiveXID()
		if snapshots, ok := e.txMgr.(interface{ OldestSnapshotXID() uint64 }); ok {
			if snapshotHorizon := snapshots.OldestSnapshotXID(); snapshotHorizon < horizon {
				horizon = snapshotHorizon
			}
		}
	}
	rowsBefore, rowsAfter := 0, 0
	for g := uint32(0); g < total; g++ {
		pid := pageIDAt(t.tableID, g)
		var pg page.Page
		if err := t.heap.ReadPage(pid, &pg); err != nil {
			return nil, err
		}
		h := pg.Header()
		var live [][]byte
		for slot := uint16(0); slot < h.NItems; slot++ {
			tuple := pg.GetTuple(slot)
			if tuple == nil {
				continue
			}
			rowsBefore++
			createdTx := binary.LittleEndian.Uint64(tuple[0:8]) & TxIDMask
			deletedTx := binary.LittleEndian.Uint64(tuple[8:16]) & TxIDMask

			isDead := false
			if deletedTx != 0 {
				if e.txMgr != nil {
					if e.txMgr.IsCommitted(deletedTx) && deletedTx < horizon {
						isDead = true
					}
				} else {
					isDead = true
				}
			} else if createdTx != 0 && e.txMgr != nil {
				if e.txMgr.IsAborted(createdTx) {
					isDead = true
				}
			}

			if !isDead {
				live = append(live, append([]byte(nil), tuple...))
				rowsAfter++
			}
		}
		// Rebuild page from live versions only
		pg.Init(page.PageTypeHeap)
		for _, tuple := range live {
			if _, err := pg.InsertTuple(tuple); err != nil {
				return nil, err
			}
		}
		// Write to shadow file
		if err := shadowHF.WritePage(pid, &pg); err != nil {
			return nil, err
		}
	}
	if err := shadowHF.Sync(); err != nil {
		return nil, err
	}
	if err := shadowHF.Close(); err != nil {
		return nil, err
	}

	// Write completion vacuum to WAL (before file replacement)
	if e.wal != nil {
		vacuumPayload := wal.WALVacuumPayload{
			DB:    dbName,
			Table: tableName,
		}
		if _, err := e.wal.Append(wal.OpVacuumCommit, vacuumPayload); err != nil {
			return nil, fmt.Errorf("vacuum: wal commit: %w", err)
		}
	}

	if data, err := os.ReadFile(e.indexMetadataPath(dbName, tableName)); err == nil {
		if err := writeDurableFile(filepath.Join(shadowPath, ".indexes.json"), data); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if _, err := e.installHeap(t, e.tablePath(dbName, tableName), shadowPath, hooks); err != nil {
		return nil, err
	}
	// Compaction keeps live rows in order. Retained versions for old snapshots
	// count towards physical stats but must not inflate the live row count.
	e.catalog.RowCounts[dbName+"/"+tableName] = int(t.rowCount.Load())
	if err := e.saveCatalogLocked(); err != nil {
		return nil, err
	}
	return &VacuumStats{
		TableName:      tableName,
		RowsBefore:     rowsBefore,
		RowsAfter:      rowsAfter,
		ReclaimedRows:  rowsBefore - rowsAfter,
		FileSizeBefore: sizeBefore,
		FileSizeAfter:  e.tableSizeLocked(dbName, tableName),
		DurationMs:     float64(time.Since(start).Microseconds()) / 1000.0,
	}, nil
}

// recoverOrphanedVacuums scans all database directories for leftover .vacuum
// shadow directories created during incomplete vacuum operations. If a crash
// occurs after the shadow file is created but before the atomic rename, the
// orphaned .vacuum directory is left behind. Since the original table file
// is still intact (rename hasn't happened yet), we simply remove the orphan.
func (e *PageStorageEngine) recoverOrphanedVacuums() {
	dbs, err := os.ReadDir(e.rootDir)
	if err != nil {
		return
	}
	for _, dbEntry := range dbs {
		if !dbEntry.IsDir() {
			continue
		}
		dbDir := filepath.Join(e.rootDir, dbEntry.Name())
		entries, err := os.ReadDir(dbDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() && strings.HasSuffix(entry.Name(), ".vacuum") {
				vacuumPath := filepath.Join(dbDir, entry.Name())
				slog.Warn("recovering orphaned vacuum directory",
					"path", vacuumPath)
				_ = os.RemoveAll(vacuumPath)
			}
		}
	}
}

func (e *PageStorageEngine) tableSizeLocked(db, table string) int64 {
	var size int64
	entries, err := os.ReadDir(e.tablePath(db, table))
	if err != nil {
		return 0
	}
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil {
			size += info.Size()
		}
	}
	return size
}

func (e *PageStorageEngine) TableVersionStats(dbName, tableName string) (*TableVersionStats, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	t, err := e.getTableLocked(dbName, tableName, false)
	if err != nil {
		return nil, err
	}

	stats := &TableVersionStats{}
	err = e.scanTuples(t, func(_ page.PageID, _ *page.Page, _ uint16, _, deletedTx uint64, _ Row) (bool, error) {
		stats.TotalRows++
		if deletedTx != 0 {
			stats.DeadRows++
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return stats, nil
}

func (e *PageStorageEngine) TableModifiedSince(db, table string, txID uint64) (bool, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.catalog.LastModified[db+"/"+table] > txID, nil
}

func (e *PageStorageEngine) CurrentTxID() uint64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.catalog.CurrentTxID
}

// SchemaVersion returns a version number that changes when any table schema is modified.
func (e *PageStorageEngine) SchemaVersion() uint64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var ver uint64
	for _, txID := range e.catalog.LastModified {
		ver += txID
	}
	return ver
}

// FinalCheckpoint flushes all dirty pages to disk.
func (e *PageStorageEngine) FinalCheckpoint() error {
	e.checkpointMu.Lock()
	defer e.checkpointMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.syncDataLocked()
}

// StartBackgroundFlush starts a background goroutine for periodic flush of dirty pages.
func (e *PageStorageEngine) StartBackgroundFlush(ctx context.Context, interval time.Duration) {
	e.bufPool.StartBackgroundFlush(ctx, interval)
}

// Close shuts down the engine and all resources.
func (e *PageStorageEngine) Close() error {
	e.checkpointMu.Lock()
	defer e.checkpointMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()

	// A failed commit Sync leaves an unknown outcome. In this case only
	// release resources: recovery must use the journal to decide what to publish.
	e.bufPool.Close()
	var err error
	if e.wal == nil || e.wal.Err() == nil {
		err = e.bufPool.FlushAll()
		if err == nil && e.catalogDirty {
			err = e.saveCatalogLocked()
		}
	}
	for _, t := range e.tables {
		err = errors.Join(err, t.heap.Sync(), t.heap.Close())
	}
	if e.wal != nil {
		err = errors.Join(err, e.wal.Close())
	}
	return err
}
