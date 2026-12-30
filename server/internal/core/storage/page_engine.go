package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unique"

	"vaultdb/internal/core/crypto"
	"vaultdb/internal/core/index"
	"vaultdb/internal/core/storage/heap"
	"vaultdb/internal/core/storage/page"
	"vaultdb/internal/core/wal"
)

// TxManager defines the transaction manager operations needed by PageStorageEngine.
type TxManager interface {
	EnsureCounterAtLeast(val uint64)
	IsCommitted(xid uint64) bool
	IsAborted(xid uint64) bool
	GetSnapshot(txID uint64) map[uint64]bool
	OldestActiveXID() uint64
}

// PageStorageEngine implements StorageEngine on top of binary page-based
// storage (internal/storage/page + internal/storage/heap), enabled via
// storage.engine: page in vaultdb.yaml.
//
// Tuple format: [0:8] created_tx LE, [8:16] deleted_tx LE, [16:] JSON row data.
// Fixed-size header allows marking deleted versions in-place with 8 bytes
// without moving the tuple — this underpins versioning (time travel) and vacuum.
//
// Secondary indexes are supported (Hash, BTree, GIN, GiST).
type PageStorageEngine struct {
	// Writers spanning several catalog lock sections hold the read side.
	// Order: checkpointMu, writeMu (for DML), then catalog / table locks.
	checkpointMu sync.RWMutex
	writeMu      sync.Mutex

	mu      LWRLock
	rootDir string

	tables  map[string]*pageTable // "db/table" → open table
	catalog pageCatalog

	wal      *wal.WAL
	txMgr    TxManager
	bufPool  *BufferPool
	pageLock *PageLockManager
	rowLock  *LockManager

	indexes   map[string]*index.IndexManager // "db/table" → index manager
	indexesMu LWRLock

	// Deferred catalog save fields. DML mutations mark the catalog dirty
	// instead of serializing to JSON after every batch. The catalog is saved
	// during checkpoints, explicit flushes, or every catalogAutoSaveInterval
	// mutations as a safety net.
	catalogDirty         bool
	catalogMutationCount uint32

	// Binary catalog cache — provides fast schema lookups without JSON parsing.
	cachedCatalog *CachedCatalog

	// schemas maps "db/table" → loaded TableSchema (kept in sync with disk).
	schemas map[string]*TableSchema

	// txCounter is an atomic counter for txID allocation, replacing the
	// e.mu-protected catalog.CurrentTxID for DML hot paths.
	txCounter atomic.Uint64

	// Subsystems — focused subsystems extracted for maintainability.
	catalogMgr *CatalogManager
	dml        *DMLExecutor
	ddl        *DDLExecutor

	tde *crypto.TDEEngine
}

type PageSlot struct {
	PID  page.PageID
	Slot uint16
}

// A position directory belongs to a single table. Store only coordinates
// local to that heap, and bind its complete in-memory identity on access.
type tupleAddress struct {
	pageNo    uint32
	segmentNo uint16
	slot      uint16
}

func addressOf(pid page.PageID, slot uint16) tupleAddress {
	return tupleAddress{pageNo: pid.PageNo, segmentNo: pid.SegmentNo, slot: slot}
}

func (addr tupleAddress) resolve(t *pageTable) PageSlot {
	return PageSlot{PID: page.PageID{HeapKey: t.heapKey, TableID: t.tableID, SegmentNo: addr.segmentNo, PageNo: addr.pageNo}, Slot: addr.slot}
}

type pageTable struct {
	heap    *heap.HeapFile
	schema  *TableSchema
	tableID uint32
	heapKey unique.Handle[string]
	mu      LWRLock // per-table lock

	posMu             LWRLock
	posDirectory      []tupleAddress
	posDirectoryValid bool

	// Per-table atomic counters. Updated by DML operations without e.mu,
	// then synced to the catalog under e.mu for persistence.
	rowCount atomic.Int64  // replaces catalog.RowCounts[key]
	lastTxID atomic.Uint64 // replaces catalog.LastModified[key]
}

func (t *pageTable) invalidatePosDirectory() {
	t.posMu.Lock()
	t.posDirectoryValid = false
	t.posMu.Unlock()
}

type pageTxStamp struct {
	TxID      uint64    `json:"tx_id"`
	Timestamp time.Time `json:"ts"`
}

type pageCatalog struct {
	CurrentTxID   uint64            `json:"current_tx_id"`
	LastModified  map[string]uint64 `json:"last_modified"`
	RowCounts     map[string]int    `json:"row_counts"`
	TxTimes       []pageTxStamp     `json:"tx_times"`
	CheckpointLSN uint64            `json:"checkpoint_lsn"`
}

const (
	pageTupleHeaderSize     = 16
	maxTxTimesEntries       = 10000
	keepTxTimesEntries      = 5000
	catalogAutoSaveInterval = 100
)

// NewPageStorageEngine opens (or creates) page storage in
// <dataDir>/pagedb.
func NewPageStorageEngine(dataDir string, w *wal.WAL, txMgr TxManager, opts ...*StorageOptions) (*PageStorageEngine, error) {
	root := filepath.Join(dataDir, "pagedb")
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, err
	}

	bufPoolSize := defaultBufferPoolCapacity
	if len(opts) > 0 && opts[0] != nil && opts[0].BufferPoolPages > 0 {
		bufPoolSize = opts[0].BufferPoolPages
	}
	bufPool := NewBufferPool(bufPoolSize)
	if w != nil {
		bufPool.SetWAL(w)
	}

	e := &PageStorageEngine{
		rootDir: root,
		tables:  make(map[string]*pageTable),
		catalog: pageCatalog{
			LastModified: make(map[string]uint64),
			RowCounts:    make(map[string]int),
		},
		wal:      w,
		txMgr:    txMgr,
		bufPool:  bufPool,
		pageLock: NewPageLockManager(),
		rowLock:  NewLockManager(),
		indexes:  make(map[string]*index.IndexManager),
		schemas:  make(map[string]*TableSchema),
	}

	catalogPath := e.catalogPath()
	binPath := e.catalogBinaryPath()

	// Always load JSON catalog for transaction state (CurrentTxID, TxTimes, etc.)
	if data, err := os.ReadFile(catalogPath); err == nil {
		if err := json.Unmarshal(data, &e.catalog); err != nil {
			return nil, fmt.Errorf("page engine: corrupt catalog %s: %w", catalogPath, err)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("page engine: read catalog: %w", err)
	}

	// Load binary catalog for fast schema metadata lookups.
	if data, err := os.ReadFile(binPath); err == nil {
		if bc, err := UnmarshalBinaryCatalog(data); err == nil {
			_, schemas := UnmarshalToPageCatalog(bc)
			e.schemas = schemas
			e.cachedCatalog, _ = NewCachedCatalog(data)
		}
	}

	if e.catalog.LastModified == nil {
		e.catalog.LastModified = make(map[string]uint64)
	}
	if e.catalog.RowCounts == nil {
		e.catalog.RowCounts = make(map[string]int)
	}
	if txMgr != nil && e.catalog.CurrentTxID > 0 {
		txMgr.EnsureCounterAtLeast(e.catalog.CurrentTxID + 1)
	}

	// Initialize atomic tx counter from catalog state so new txIDs
	// continue from where the last session left off.
	e.txCounter.Store(e.catalog.CurrentTxID)

	// Initialize subsystems.
	e.catalogMgr = NewCatalogManager()
	e.dml = NewDMLExecutor(e)
	e.ddl = NewDDLExecutor(e)

	return e, nil
}

// RecoverFromWAL replays WAL on page engine startup.
func (e *PageStorageEngine) RecoverFromWAL() error {
	return e.recoverFromWAL(nil, nil)
}

// The optional barriers allow crash tests to interrupt the actual replay.
func (e *PageStorageEngine) recoverFromWAL(afterRedo, afterFirstUndo func()) error {
	e.checkpointMu.Lock()
	defer e.checkpointMu.Unlock()
	previous, err := e.recoverHeapSwaps()
	if err != nil {
		return fmt.Errorf("resolve heap swap: %w", err)
	}
	// Clean up any incomplete ALTER TABLE rewrites before WAL replay
	e.recoverIncompleteRewrites()

	// Clean up any orphaned vacuum shadow directories
	e.recoverOrphanedVacuums()

	if e.wal == nil {
		if err := e.ensureAllTablesOpen(previous); err != nil {
			return err
		}
		if err := e.validateRowsAndRestoreIndexes(); err != nil {
			return err
		}
		return retirePreviousHeaps(previous)
	}
	if err := e.wal.Err(); err != nil {
		return err
	}

	// Phase 1: Analysis — determine which transactions are committed
	committed, inProgress, err := e.wal.AnalyzeTransactions()
	if err != nil {
		return fmt.Errorf("wal analysis: %w", err)
	}

	// Ensure the txMgr knows about all committed WAL transactions so that
	// recalculateCatalog can identify live tuples. Without this, fresh txMgr
	// instances would skip tuples whose createdTx exceeds the stale catalog
	// CurrentTxID (which may not have been saved if catalog saves are deferred).
	if len(committed) > 0 {
		var maxCommitted uint64
		for xid := range committed {
			if xid > maxCommitted {
				maxCommitted = xid
			}
		}
		e.ensureNextTxIDAtLeast(maxCommitted + 1)
	}

	slog.Info("WAL recovery: analysis complete",
		"committed", len(committed),
		"in_progress", len(inProgress))

	// Replay opens each heap on demand. A schema write may restore missing
	// metadata, and a legacy TRUNCATE may need to recreate segment zero.
	if err := e.redoPhase(); err != nil {
		return fmt.Errorf("wal redo: %w", err)
	}
	if err := e.ensureAllTablesOpen(previous); err != nil {
		return fmt.Errorf("discover tables during WAL recovery: %w", err)
	}
	if afterRedo != nil {
		afterRedo()
	}

	// Phase 3: Undo — roll back uncommitted transactions
	if err := e.undoPhase(committed, afterFirstUndo); err != nil {
		return fmt.Errorf("wal undo: %w", err)
	}

	// Redo and undo write the heap directly. Drop stale cached copies
	// before using the same durability barrier as a regular checkpoint.
	e.mu.Lock()
	for _, t := range e.tables {
		e.bufPool.invalidateHeap(t.tableID, t.heapKey, true)
		t.heap.InvalidatePageCount()
	}
	err = e.syncDataLocked()
	e.mu.Unlock()
	if err != nil {
		return fmt.Errorf("sync data during recovery: %w", err)
	}

	// Recalculate catalog from actual table state to fix any inconsistencies
	if err := e.recalculateCatalog(); err != nil {
		return err
	}
	if err := e.validateRowsAndRestoreIndexes(); err != nil {
		return err
	}

	// Write checkpoint record to WAL, then save catalog with LSN,
	// then truncate WAL — same order as in doCheckpoint.
	checkpointLSN, err := e.wal.WriteCheckpointRecord()
	if err != nil {
		return fmt.Errorf("checkpoint: write checkpoint record after recovery: %w", err)
	}

	e.mu.Lock()
	e.catalog.CheckpointLSN = checkpointLSN
	if err := e.saveCatalogLocked(); err != nil {
		e.mu.Unlock()
		return fmt.Errorf("checkpoint: save catalog after recovery: %w", err)
	}
	e.mu.Unlock()

	if err := e.wal.TruncateWAL(); err != nil {
		return fmt.Errorf("checkpoint: truncate wal after recovery: %w", err)
	}
	if err := retirePreviousHeaps(previous); err != nil {
		return err
	}

	slog.Info("WAL recovery: complete",
		"replayed", len(committed),
		"rolled_back", len(inProgress))

	return nil
}

// recalculateCatalog rebuilds catalog row counts from actual table state.
// Called after WAL replay to fix any inconsistencies between catalog and heap.
func (e *PageStorageEngine) recalculateCatalog() error {
	e.mu.Lock()
	defer e.mu.Unlock()

	for key, t := range e.tables {
		count := 0
		if err := e.scanTuples(t, func(pid page.PageID, pg *page.Page, slot uint16, createdTx, deletedTx uint64, _ Row) (bool, error) {

			if deletedTx == 0 {
				if e.txMgr != nil && !e.txMgr.IsCommitted(createdTx) {
					return false, nil
				}
				count++
			}
			return false, nil
		}); err != nil {
			return fmt.Errorf("recalculate %s: %w", key, err)
		}
		e.catalog.RowCounts[key] = count
		t.rowCount.Store(int64(count))
		if lm, ok := e.catalog.LastModified[key]; ok {
			t.lastTxID.Store(lm)
		}
	}

	return nil
}

func (e *PageStorageEngine) validateRowsAndRestoreIndexes() error {
	if err := e.validateRecoveredRows(); err != nil {
		return err
	}
	for key := range e.tables {
		db, table, _ := strings.Cut(key, "/")
		if err := e.loadIndexes(db, table); err != nil {
			return fmt.Errorf("restore indexes for %s: %w", key, err)
		}
	}
	return nil
}

// ensureAllTablesOpen discovers all tables on disk and opens them into e.tables.
func (e *PageStorageEngine) ensureAllTablesOpen(previous map[string]struct{}) error {
	dbs, err := os.ReadDir(e.rootDir)
	if err != nil {
		return err
	}
	for _, dbEntry := range dbs {
		if !dbEntry.IsDir() {
			continue
		}
		dbName := dbEntry.Name()
		tables, err := os.ReadDir(e.dbPath(dbName))
		if err != nil {
			return fmt.Errorf("discover tables in %s: %w", dbName, err)
		}
		for _, tblEntry := range tables {
			if !tblEntry.IsDir() {
				continue
			}
			tableName := tblEntry.Name()
			if _, ok := previous[e.tablePath(dbName, tableName)]; ok {
				continue
			}
			key := dbName + "/" + tableName
			if _, ok := e.tables[key]; ok {
				continue
			}
			if _, err := e.getTableLocked(dbName, tableName, true); err != nil {
				return fmt.Errorf("open table %s: %w", key, err)
			}
		}
	}
	return e.validateRecoveredConstraints()
}

func (e *PageStorageEngine) redoPhase() error {
	return e.wal.ReplayCurrentHeaps(func(entry wal.Entry) error {
		switch entry.OpType {
		case wal.OpPageInsert:
			decoded, err := wal.DecodeWALPayload(entry.Payload, entry.OpType)
			if err != nil {
				return err
			}
			return e.redoInsert(decoded.(wal.WALPageInsertPayload))
		case wal.OpPageDelete, wal.OpPageUpdateXMax:
			decoded, err := wal.DecodeWALPayload(entry.Payload, entry.OpType)
			if err != nil {
				return err
			}
			return e.redoDelete(decoded.(wal.WALPageDeletePayload))
		case wal.OpSchemaWrite:
			decoded, err := wal.DecodeWALPayload(entry.Payload, entry.OpType)
			if err != nil {
				return err
			}
			return e.redoSchemaWrite(decoded.(wal.WALSchemaWritePayload))
		case wal.OpRewriteBegin:
			decoded, err := wal.DecodeWALPayload(entry.Payload, entry.OpType)
			if db, table := extractRewriteFields(decoded, err); db != "" {
				slog.Warn("WAL recovery: incomplete table rewrite detected (OpRewriteBegin without OpRewriteCommit)",
					"db", db, "table", table, "txid", entry.TxID)
			}
		case wal.OpRewriteCommit, wal.OpRewriteData:
			// Rewrite already completed — nothing to redo (data was written to heap)
		case wal.OpTruncateTable:
			decoded, err := wal.DecodeWALPayload(entry.Payload, entry.OpType)
			if err != nil {
				return err
			}
			return e.redoTruncateTable(decoded.(wal.WALTruncateTablePayload))
		case wal.OpFullPageImage:
			decoded, err := wal.DecodeWALPayload(entry.Payload, entry.OpType)
			if err != nil {
				return err
			}
			return e.replayFullPageImage(decoded.(wal.FullPageImagePayload))
		}
		return nil // other types — skip
	})
}

// A logged abort does not prove that the compensating heap writes reached
// disk. Treat both aborted and undecided physical records as losers, even
// after a second crash during recovery. No new decision records are needed.
func (e *PageStorageEngine) undoPhase(committed map[uint64]bool, afterFirstUndo func()) error {
	return e.wal.ReplayCurrentHeaps(func(entry wal.Entry) error {
		if committed[entry.TxID] {
			return nil
		}
		switch entry.OpType {
		case wal.OpPageInsert:
			decoded, err := wal.DecodeWALPayload(entry.Payload, entry.OpType)
			if err != nil {
				return err
			}
			if err := e.undoInsert(decoded.(wal.WALPageInsertPayload), entry.TxID); err != nil {
				return err
			}
		case wal.OpPageDelete, wal.OpPageUpdateXMax:
			decoded, err := wal.DecodeWALPayload(entry.Payload, entry.OpType)
			if err != nil {
				return err
			}
			if err := e.undoDelete(decoded.(wal.WALPageDeletePayload)); err != nil {
				return err
			}
		default:
			return nil
		}
		if afterFirstUndo != nil {
			afterFirstUndo()
			afterFirstUndo = nil
		}
		return nil
	})
}

// A skipped physical record could be the only copy of a committed row.
// Any open error must stop recovery before the checkpoint retires the WAL.
func (e *PageStorageEngine) replayTableLocked(db, table string) (*pageTable, error) {
	if err := validateObjectName(db); err != nil {
		return nil, err
	}
	if err := validateObjectName(table); err != nil {
		return nil, err
	}
	t, err := e.getTableLocked(db, table, true)
	if err != nil {
		return nil, fmt.Errorf("open table %s/%s: %w", db, table, err)
	}
	return t, nil
}

func (e *PageStorageEngine) redoInsert(p wal.WALPageInsertPayload) error {
	if p.XID > 0 {
		e.ensureNextTxIDAtLeast(p.XID + 1)
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	key := p.DB + "/" + p.Table
	t, err := e.replayTableLocked(p.DB, p.Table)
	if err != nil {
		return err
	}

	// Restore tuple on page
	pid := page.PageID{HeapKey: t.heapKey, TableID: t.tableID, SegmentNo: p.SegmentNo, PageNo: p.PageNo}
	var pg page.Page
	count, err := t.heap.PageCount()
	if err != nil {
		return err
	}
	global := uint32(pid.SegmentNo)*page.PagesPerSegment + pid.PageNo
	if global < count {
		if err := t.heap.ReadPage(pid, &pg); err != nil {
			return err
		}
	} else {
		if global != count {
			return fmt.Errorf("missing heap pages before %v", pid)
		}
		// Page does not exist — create a new one
		newPid, newPg, err := t.heap.AllocatePage(page.PageTypeHeap)
		if err != nil {
			return err
		}
		// Fix TableID: AllocatePage doesn't know about tableID
		newPid.TableID, newPid.HeapKey = t.tableID, t.heapKey
		pg = *newPg
		pid = newPid
	}

	// An older engine may have set hint/HOT bits in the high XID bits.
	if existing := pg.GetTuple(p.SlotNo); len(existing) >= 16 && len(p.TupleData) >= 16 &&
		binary.LittleEndian.Uint64(existing)&TxIDMask == p.XID && bytes.Equal(existing[16:], p.TupleData[16:]) {
		return nil
	}
	if err := pg.InsertTupleAt(p.SlotNo, p.TupleData); err != nil {
		return err
	}

	if err := t.heap.WritePage(pid, &pg); err != nil {
		return err
	}
	if e.bufPool != nil {
		e.bufPool.InvalidatePage(pid)
	}

	// Update catalog
	e.catalog.RowCounts[key]++
	return nil
}

func (e *PageStorageEngine) redoDelete(p wal.WALPageDeletePayload) error {
	if p.XMax > 0 {
		e.ensureNextTxIDAtLeast(p.XMax + 1)
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	key := p.DB + "/" + p.Table
	t, err := e.replayTableLocked(p.DB, p.Table)
	if err != nil {
		return err
	}

	// Mark tuple as deleted (set XMax)
	pid := page.PageID{HeapKey: t.heapKey, TableID: t.tableID, SegmentNo: p.SegmentNo, PageNo: p.PageNo}
	var pg page.Page
	if err := t.heap.ReadPage(pid, &pg); err != nil {
		return err
	}

	tuple := pg.GetTuple(p.SlotNo)
	if tuple == nil {
		return nil
	}

	// Set XMax (deleted_tx)
	binary.LittleEndian.PutUint64(tuple[8:16], p.XMax)

	if err := t.heap.WritePage(pid, &pg); err != nil {
		return err
	}

	// Update catalog
	e.catalog.RowCounts[key]--
	if e.catalog.RowCounts[key] < 0 {
		e.catalog.RowCounts[key] = 0
	}
	return nil
}

func (e *PageStorageEngine) redoSchemaWrite(p wal.WALSchemaWritePayload) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if err := validateObjectName(p.DB); err != nil {
		return err
	}
	if err := validateObjectName(p.Table); err != nil {
		return err
	}
	var schema TableSchema
	if err := json.Unmarshal([]byte(p.Schema), &schema); err != nil {
		return fmt.Errorf("invalid schema for %s/%s: %w", p.DB, p.Table, err)
	}
	if err := writeDurableFile(e.schemaPathFor(p.DB, p.Table), []byte(p.Schema)); err != nil {
		return err
	}
	key := p.DB + "/" + p.Table
	schema.Database, schema.Name = p.DB, p.Table
	e.schemas[key] = &schema
	if t := e.tables[key]; t != nil {
		t.schema = &schema
	}
	return nil
}

func (e *PageStorageEngine) redoTruncateTable(p wal.WALTruncateTablePayload) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if err := validateObjectName(p.DB); err != nil {
		return err
	}
	if err := validateObjectName(p.Table); err != nil {
		return err
	}
	key := p.DB + "/" + p.Table
	if t := e.tables[key]; t != nil {
		e.bufPool.invalidateHeap(t.tableID, t.heapKey, true)
		if err := t.heap.Close(); err != nil {
			return fmt.Errorf("redo truncate: close heap: %w", err)
		}
		delete(e.tables, key)
	}

	// Remove all segment files and recreate fresh heap
	tableDir := e.tablePath(p.DB, p.Table)
	entries, err := os.ReadDir(tableDir)
	if err != nil {
		return fmt.Errorf("redo truncate: read dir: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".heap") {
			if err := os.Remove(filepath.Join(tableDir, entry.Name())); err != nil {
				return fmt.Errorf("redo truncate: remove segment: %w", err)
			}
		}
	}

	hf, err := heap.CreateHeapFile(tableDir)
	if err != nil {
		return fmt.Errorf("redo truncate: create heap: %w", err)
	}
	if err := hf.Close(); err != nil {
		return fmt.Errorf("redo truncate: close fresh heap: %w", err)
	}
	e.catalog.RowCounts[key] = 0
	_, err = e.replayTableLocked(p.DB, p.Table)
	return err
}

func (e *PageStorageEngine) replayFullPageImage(p wal.FullPageImagePayload) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	t, err := e.replayTableLocked(p.DB, p.Table)
	if err != nil {
		return err
	}

	if len(p.PageData) != page.PageSize {
		return fmt.Errorf("full page image: invalid page data size %d (expected %d)", len(p.PageData), page.PageSize)
	}

	pid := page.PageID{HeapKey: t.heapKey, TableID: t.tableID, SegmentNo: p.SegmentNo, PageNo: p.PageNo}
	var pg page.Page
	copy(pg[:], p.PageData)

	if err := t.heap.WritePage(pid, &pg); err != nil {
		return fmt.Errorf("full page image: write page %v: %w", pid, err)
	}

	slog.Info("WAL recovery: replayed full page image",
		"db", p.DB, "table", p.Table, "segment", p.SegmentNo, "page", p.PageNo)
	return nil
}

// extractRewriteFields extracts db/table from a decoded WALRewritePayload.
func extractRewriteFields(decoded interface{}, err error) (string, string) {
	if err != nil {
		return "", ""
	}
	if p, ok := decoded.(wal.WALRewritePayload); ok {
		return p.DB, p.Table
	}
	return "", ""
}

func (e *PageStorageEngine) undoInsert(p wal.WALPageInsertPayload, xid uint64) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	key := p.DB + "/" + p.Table
	t, ok := e.tables[key]
	if !ok {
		return nil
	}

	// Undo INSERT = mark tuple as dead (XMax = xid)
	pid := page.PageID{HeapKey: t.heapKey, TableID: t.tableID, SegmentNo: p.SegmentNo, PageNo: p.PageNo}
	var pg page.Page
	if err := t.heap.ReadPage(pid, &pg); err != nil {
		return err
	}

	tuple := pg.GetTuple(p.SlotNo)
	if len(tuple) < 16 || binary.LittleEndian.Uint64(tuple)&TxIDMask != xid {
		return nil
	}

	// Set XMax = xid (mark as deleted)
	binary.LittleEndian.PutUint64(tuple[8:16], xid)

	if err := t.heap.WritePage(pid, &pg); err != nil {
		return err
	}
	if e.bufPool != nil {
		e.bufPool.InvalidatePage(pid)
	}

	// Update catalog
	e.catalog.RowCounts[key]--
	if e.catalog.RowCounts[key] < 0 {
		e.catalog.RowCounts[key] = 0
	}
	return nil
}

func (e *PageStorageEngine) undoDelete(p wal.WALPageDeletePayload) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	key := p.DB + "/" + p.Table
	t, ok := e.tables[key]
	if !ok {
		return nil
	}

	// Undo DELETE = clear XMax (restore tuple)
	pid := page.PageID{HeapKey: t.heapKey, TableID: t.tableID, SegmentNo: p.SegmentNo, PageNo: p.PageNo}
	var pg page.Page
	if err := t.heap.ReadPage(pid, &pg); err != nil {
		return err
	}

	tuple := pg.GetTuple(p.SlotNo)
	// Do not resurrect a row inserted and deleted by the same loser, or
	// overwrite a later successful deletion of this row.
	if len(tuple) < 16 || binary.LittleEndian.Uint64(tuple[8:])&TxIDMask != p.XMax || binary.LittleEndian.Uint64(tuple)&TxIDMask == p.XMax {
		return nil
	}

	// Zero out XMax (restore tuple)
	binary.LittleEndian.PutUint64(tuple[8:16], 0)

	if err := t.heap.WritePage(pid, &pg); err != nil {
		return err
	}

	// Update catalog
	e.catalog.RowCounts[key]++
	return nil
}

// CheckpointLoop periodically publishes a durable full checkpoint.
func (e *PageStorageEngine) CheckpointLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// Shutdown calls FinalCheckpoint after draining connections.
			return
		case <-ticker.C:
			if err := e.doCheckpoint(); err != nil {
				slog.Error("checkpoint failed", "error", err)
			}
		}
	}
}

func (e *PageStorageEngine) doCheckpoint() error {
	return e.checkpoint(nil)
}

// checkpoint deliberately stops writers. WAL record IDs are transaction IDs,
// not offsets: a partial flush by ID cannot justify discarding the whole log.
// afterFlush is a test barrier. It must not synchronously re-enter the engine.
func (e *PageStorageEngine) checkpoint(afterFlush func()) error {
	return e.checkpointWithSync(afterFlush, nil)
}

func (e *PageStorageEngine) checkpointWithSync(afterFlush func(), sync syncPath) error {
	e.checkpointMu.Lock()
	defer e.checkpointMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.checkpointLockedWithSync(afterFlush, sync)
}

func (e *PageStorageEngine) checkpointLocked(afterFlush func()) error {
	return e.checkpointLockedWithSync(afterFlush, nil)
}

func (e *PageStorageEngine) checkpointLockedWithSync(afterFlush func(), sync syncPath) error {
	if err := e.syncDataLockedWith(sync); err != nil {
		return fmt.Errorf("checkpoint data: %w", err)
	}
	if afterFlush != nil {
		afterFlush()
	}
	if e.wal != nil {
		checkpointID, err := e.wal.WriteCheckpointRecord()
		if err != nil {
			return fmt.Errorf("checkpoint marker: %w", err)
		}
		e.catalog.CheckpointLSN = checkpointID
	}
	if err := e.saveCatalogLockedWith(sync); err != nil {
		return fmt.Errorf("checkpoint catalog: %w", err)
	}
	e.catalogDirty = false
	e.catalogMutationCount = 0
	if e.wal != nil {
		if err := e.wal.TruncateWAL(); err != nil {
			return fmt.Errorf("checkpoint truncate: %w", err)
		}
	}
	return nil
}

// FlushAll syncs the WAL before writing pages. mmap writes still need a
// separate heap sync. Keep the WAL on any failure, including a pinned page.
func (e *PageStorageEngine) syncDataLocked() error {
	return e.syncDataLockedWith(nil)
}

func (e *PageStorageEngine) syncDataLockedWith(sync syncPath) error {
	if err := e.bufPool.FlushAll(); err != nil {
		return err
	}
	dbDirs := make(map[string]struct{})
	for key, t := range e.tables {
		if err := t.heap.SyncSegments(sync); err != nil {
			return fmt.Errorf("heap %s: %w", key, err)
		}
		tableDir := filepath.Join(e.rootDir, key)
		if err := syncDirectoryWith(tableDir, sync); err != nil {
			return err
		}
		dbDirs[filepath.Dir(tableDir)] = struct{}{}
	}
	// Persist table directory entries as well as the contents of the tables.
	// The catalog publish syncs rootDir; its own entry lives in dataDir.
	for dbDir := range dbDirs {
		if err := syncDirectoryWith(dbDir, sync); err != nil {
			return err
		}
	}
	return syncDirectoryWith(filepath.Dir(e.rootDir), sync)
}

func (e *PageStorageEngine) catalogPath() string {
	return filepath.Join(e.rootDir, "_catalog.json")
}

func (e *PageStorageEngine) catalogBinaryPath() string {
	return filepath.Join(e.rootDir, "_catalog.bin")
}

func (e *PageStorageEngine) dbPath(db string) string {
	return filepath.Join(e.rootDir, db)
}

func (e *PageStorageEngine) DataDir() string {
	return e.rootDir
}

func (e *PageStorageEngine) tablePath(db, table string) string {
	return filepath.Join(e.rootDir, db, table)
}

func (e *PageStorageEngine) schemaPathFor(db, table string) string {
	return filepath.Join(e.tablePath(db, table), "_schema.json")
}

// getPage loads a page from buffer pool or disk.
func (e *PageStorageEngine) getPage(pid page.PageID, hf *heap.HeapFile, db, table string) (*page.Page, error) {
	pg, _, err := e.bufPool.FetchPage(pid, hf, db, table)
	if err != nil {
		return nil, err
	}
	return pg, nil
}

// unpinPage releases a page in buffer pool.
func (e *PageStorageEngine) unpinPage(pid page.PageID, dirty bool) {
	e.bufPool.UnpinPage(pid, dirty)
}

// saveCatalogLocked saves the catalog; called under write lock.
// Saves both JSON (backward compat) and binary (fast read) formats.
func (e *PageStorageEngine) saveCatalogLocked() error {
	return e.saveCatalogLockedWith(nil)
}

func (e *PageStorageEngine) saveCatalogLockedWith(sync syncPath) error {
	// Recovery may have advanced only the in-memory counter. Persist the high
	// water mark before retiring the WAL, or the next reopen can hide replayed rows.
	e.catalog.CurrentTxID = max(e.catalog.CurrentTxID, e.txCounter.Load())
	data, err := json.MarshalIndent(&e.catalog, "", "  ")
	if err != nil {
		return err
	}
	// Write the derived schema cache first. The JSON file publishes the
	// checkpoint only after both temporary files have been synced.
	binData, err := MarshalCatalog(&e.catalog, e.schemas)
	if err != nil {
		return err
	}
	if err := writeDurableFileWith(e.catalogBinaryPath(), binData, sync); err != nil {
		return err
	}
	return writeDurableFileWith(e.catalogPath(), data, sync)
}

// markCatalogDirty marks the catalog as needing a disk flush. Called under e.mu
// after DML mutations (InsertRows, UpdateRows, DeleteRows). Auto-saves every
// catalogAutoSaveInterval mutations as a safety net against long gaps between
// checkpoints.
func (e *PageStorageEngine) markCatalogDirty() {
	e.catalogDirty = true
	e.catalogMutationCount++
	if e.catalogMutationCount >= catalogAutoSaveInterval {
		e.catalogMutationCount = 0
		if err := e.saveCatalogLocked(); err != nil {
			slog.Error("catalog auto-save failed", "error", err)
		} else {
			e.catalogDirty = false
		}
	}
}

func (e *PageStorageEngine) ensureNextTxIDAtLeast(val uint64) {
	for {
		cur := e.txCounter.Load()
		if cur >= val {
			break
		}
		if e.txCounter.CompareAndSwap(cur, val) {
			break
		}
	}
	if e.txMgr != nil {
		e.txMgr.EnsureCounterAtLeast(val)
	}
}

// nextTxID atomically allocates a new transaction ID without holding e.mu.
// This replaces the mu-protected path for DML hot paths.
func (e *PageStorageEngine) nextTxID() uint64 {
	txID := e.txCounter.Add(1)
	if e.txMgr != nil {
		e.txMgr.EnsureCounterAtLeast(txID + 1)
	}
	return txID
}

// nextTxLocked allocates a new txID and records its timestamp (for AS OF).
func (e *PageStorageEngine) nextTxLocked() uint64 {
	txID := e.txCounter.Add(1)
	e.catalog.CurrentTxID = txID
	e.catalog.TxTimes = append(e.catalog.TxTimes, pageTxStamp{
		TxID:      txID,
		Timestamp: time.Now(),
	})
	if len(e.catalog.TxTimes) > maxTxTimesEntries {
		e.catalog.TxTimes = e.catalog.TxTimes[len(e.catalog.TxTimes)-keepTxTimesEntries:]
	}
	if e.txMgr != nil {
		e.txMgr.EnsureCounterAtLeast(txID + 1)
	}
	return txID
}

// ── Tuple encoding ──────────────────────────────────────────────────────────

func encodePageTuple(createdTx, deletedTx uint64, row Row) ([]byte, error) {
	return EncodeRow(createdTx, deletedTx, row)
}

func decodePageTuple(tuple []byte, schema *TableSchema) (createdTx, deletedTx uint64, row Row, err error) {
	return DecodeRow(tuple, schema)
}

// ── Databases ───────────────────────────────────────────────────────────────

func (e *PageStorageEngine) CreateDatabase(name string) error {
	if err := validateObjectName(name); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	path := e.dbPath(name)
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("database '%s' already exists", name)
	}
	return os.MkdirAll(path, 0o750)
}

func (e *PageStorageEngine) DropDatabase(name string) error {
	if err := validateObjectName(name); err != nil {
		return err
	}
	e.checkpointMu.Lock()
	defer e.checkpointMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, err := os.Stat(e.dbPath(name)); err != nil {
		return fmt.Errorf("database '%s' does not exist", name)
	}
	// Retire physical WAL records before the same path can be reused.
	if e.wal != nil {
		if err := e.checkpointLocked(nil); err != nil {
			return err
		}
	}
	prefix := name + "/"
	for key, t := range e.tables {
		if strings.HasPrefix(key, prefix) {
			t.mu.Lock()
			e.bufPool.invalidateHeap(t.tableID, t.heapKey, true)
			err := t.heap.Close()
			t.mu.Unlock()
			if err != nil {
				return err
			}
			delete(e.tables, key)
			delete(e.schemas, key)
			delete(e.catalog.LastModified, key)
			delete(e.catalog.RowCounts, key)
		}
	}
	e.indexesMu.Lock()
	for key := range e.indexes {
		if strings.HasPrefix(key, prefix) {
			delete(e.indexes, key)
		}
	}
	e.indexesMu.Unlock()
	if err := os.RemoveAll(e.dbPath(name)); err != nil {
		return err
	}
	return e.saveCatalogLocked()
}

func (e *PageStorageEngine) DatabaseExists(name string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	info, err := os.Stat(e.dbPath(name))
	return err == nil && info.IsDir()
}

func (e *PageStorageEngine) ListDatabases() ([]string, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	entries, err := os.ReadDir(e.rootDir)
	if err != nil {
		return nil, err
	}
	var dbs []string
	for _, entry := range entries {
		if entry.IsDir() {
			dbs = append(dbs, entry.Name())
		}
	}
	sort.Strings(dbs)
	return dbs, nil
}

// ── Tables ──────────────────────────────────────────────────────────────────

func (e *PageStorageEngine) CreateTable(dbName string, schema TableSchema) error {
	if err := validateObjectName(dbName); err != nil {
		return err
	}
	if err := validateObjectName(schema.Name); err != nil {
		return err
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if _, err := os.Stat(e.dbPath(dbName)); err != nil {
		return fmt.Errorf("database '%s' does not exist", dbName)
	}
	path := e.tablePath(dbName, schema.Name)
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("table '%s' already exists", schema.Name)
	}

	hf, err := heap.CreateHeapFile(path)
	if err != nil {
		return err
	}

	hf.SetTDEEngine(e.tde)
	schema.Database = dbName
	if schema.CreatedAt.IsZero() {
		schema.CreatedAt = time.Now()
	}
	if err := e.writeSchemaLocked(dbName, schema.Name, &schema); err != nil {
		_ = hf.Close()
		return err
	}

	key := dbName + "/" + schema.Name
	tid := tableIDFromPath(path)
	e.bufPool.invalidateHeap(tid, unique.Make(path), false)
	pt := &pageTable{heap: hf, schema: &schema, tableID: tid, heapKey: unique.Make(path)}
	pt.rowCount.Store(0)
	pt.lastTxID.Store(0)
	e.tables[key] = pt
	e.schemas[key] = &schema
	e.catalog.RowCounts[key] = 0

	// Auto-create BTree index on PRIMARY KEY columns
	for i, col := range schema.Columns {
		if col.PrimaryKey {
			mgr := e.getOrCreateIndexManager(dbName, schema.Name)
			idxName := fmt.Sprintf("pk_%s_%s", schema.Name, col.Name)
			idx := index.NewBTreeIndex(idxName, col.Name, i)
			mgr.Add(idx)
			if err := e.saveIndexesMetadata(dbName, schema.Name, mgr); err != nil {
				return err
			}
		}
	}

	return e.saveCatalogLocked()
}

// writeSchemaLocked writes the JSON schema to disk. Before writing, a
// WAL entry OpSchemaWrite is emitted so that recovery can overwrite the schema.
func (e *PageStorageEngine) writeSchemaLocked(db, table string, schema *TableSchema) error {
	data, err := json.MarshalIndent(schema, "", "  ")
	if err != nil {
		return err
	}
	if e.wal != nil {
		payload := wal.WALSchemaWritePayload{
			DB:     db,
			Table:  table,
			Schema: string(data),
		}
		if _, err := e.wal.Append(wal.OpSchemaWrite, payload); err != nil {
			return err
		}
	}
	if err := writeDurableFile(e.schemaPathFor(db, table), data); err != nil {
		return err
	}
	return syncDirectory(e.dbPath(db))
}

// getTableForLock returns a table with the per-table mutex held.
// write=true — full Lock (for writes), write=false — RLock (for reads).
// Caller must call t.mu.RUnlock() or t.mu.Unlock() when done.
func (e *PageStorageEngine) getTableForLock(db, table string, write bool) (*pageTable, error) {
	t, err := e.getOrCreateTable(db, table)
	if err != nil {
		return nil, err
	}
	if write {
		t.mu.Lock()
	} else {
		t.mu.RLock()
	}
	return t, nil
}

func (e *PageStorageEngine) getTableForRead(db, table string) (*pageTable, error) {
	return e.getTableForLock(db, table, false)
}

func (e *PageStorageEngine) getTableForWrite(db, table string) (*pageTable, error) {
	return e.getTableForLock(db, table, true)
}

// getOrCreateTable returns a table from cache or opens it from disk.
// Does not acquire per-table lock — that is the caller's responsibility.
func (e *PageStorageEngine) getOrCreateTable(db, table string) (*pageTable, error) {
	key := db + "/" + table
	path := e.tablePath(db, table)

	// Fast path: table already in cache
	e.mu.RLock()
	t, ok := e.tables[key]
	if ok {
		e.mu.RUnlock()
		return t, nil
	}
	e.mu.RUnlock()

	// Slow path: open and cache
	e.mu.Lock()
	t, ok = e.tables[key]
	if !ok {
		if _, err := os.Stat(path); err != nil {
			e.mu.Unlock()
			return nil, fmt.Errorf("table '%s' does not exist", table)
		}
		hf, err := heap.OpenHeapFile(path)
		if err != nil {
			e.mu.Unlock()
			return nil, err
		}
		data, err := os.ReadFile(e.schemaPathFor(db, table))
		if err != nil {
			_ = hf.Close()
			e.mu.Unlock()
			return nil, err
		}
		var schema TableSchema
		if err := json.Unmarshal(data, &schema); err != nil {
			_ = hf.Close()
			e.mu.Unlock()
			return nil, err
		}
		// A crash can publish the directory rename before the schema refresh.
		schema.Database, schema.Name = db, table
		hf.SetTDEEngine(e.tde)
		tid := tableIDFromPath(path)
		t = &pageTable{heap: hf, schema: &schema, tableID: tid, heapKey: unique.Make(path)}
		if rc, ok := e.catalog.RowCounts[key]; ok {
			t.rowCount.Store(int64(rc))
		}
		if lm, ok := e.catalog.LastModified[key]; ok {
			t.lastTxID.Store(lm)
		}
		e.tables[key] = t
		e.schemas[key] = t.schema
	}
	e.mu.Unlock()
	return t, nil
}

// getTableLocked opens a table lazily and caches it.
// Called under any of e.mu's locks; modifying e.tables is only safe under
// the write lock, so the readOnly path does not cache on RLock.
func (e *PageStorageEngine) getTableLocked(db, table string, cache bool) (*pageTable, error) {
	key := db + "/" + table
	if t, ok := e.tables[key]; ok {
		return t, nil
	}

	path := e.tablePath(db, table)
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("table '%s' does not exist", table)
	}

	hf, err := heap.OpenHeapFile(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(e.schemaPathFor(db, table))
	if err != nil {
		_ = hf.Close()
		return nil, err
	}
	var schema TableSchema
	if err := json.Unmarshal(data, &schema); err != nil {
		_ = hf.Close()
		return nil, err
	}

	// A crash can publish the directory rename before the schema refresh.
	schema.Database, schema.Name = db, table
	hf.SetTDEEngine(e.tde)
	tid := tableIDFromPath(path)
	t := &pageTable{heap: hf, schema: &schema, tableID: tid, heapKey: unique.Make(path)}
	if rc, ok := e.catalog.RowCounts[key]; ok {
		t.rowCount.Store(int64(rc))
	}
	if lm, ok := e.catalog.LastModified[key]; ok {
		t.lastTxID.Store(lm)
	}
	if cache {
		e.tables[key] = t
		e.schemas[key] = t.schema
	}
	return t, nil
}

// SetTDEEngine sets the Transparent Data Encryption engine.
func (e *PageStorageEngine) SetTDEEngine(tde *crypto.TDEEngine) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tde = tde
	for _, t := range e.tables {
		if t.heap != nil {
			t.heap.SetTDEEngine(tde)
		}
	}
}

func (e *PageStorageEngine) DropTable(dbName, tableName string) error {
	if err := validateObjectName(dbName); err != nil {
		return err
	}
	if err := validateObjectName(tableName); err != nil {
		return err
	}
	e.checkpointMu.Lock()
	defer e.checkpointMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	key := dbName + "/" + tableName
	path := e.tablePath(dbName, tableName)
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("table '%s' does not exist", tableName)
	}
	t := e.tables[key]
	if t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
	}
	// The WAL identifies heaps by name. Do not replay old slots into a
	// table subsequently created under the same name.
	if e.wal != nil {
		if err := e.checkpointLocked(nil); err != nil {
			return err
		}
	}
	if t != nil {
		e.bufPool.invalidateHeap(t.tableID, t.heapKey, true)
		if err := t.heap.Close(); err != nil {
			return err
		}
		delete(e.tables, key)
		delete(e.schemas, key)
	}
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	e.indexesMu.Lock()
	delete(e.indexes, key)
	e.indexesMu.Unlock()
	if err := syncDirectory(e.dbPath(dbName)); err != nil {
		return err
	}
	delete(e.catalog.LastModified, key)
	delete(e.catalog.RowCounts, key)
	return e.saveCatalogLocked()
}

func (e *PageStorageEngine) TableExists(dbName, tableName string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if _, ok := e.tables[dbName+"/"+tableName]; ok {
		return true
	}
	info, err := os.Stat(e.tablePath(dbName, tableName))
	return err == nil && info.IsDir()
}

func (e *PageStorageEngine) ListTables(dbName string) ([]TableInfo, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	entries, err := os.ReadDir(e.dbPath(dbName))
	if err != nil {
		return nil, fmt.Errorf("database '%s' does not exist", dbName)
	}

	var infos []TableInfo
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		key := dbName + "/" + name
		var info TableInfo
		if t, ok := e.tables[key]; ok {
			// Read from per-table atomic counters (lock-free).
			info = TableInfo{Name: name, RowCount: int(t.rowCount.Load())}
		} else {
			info = TableInfo{Name: name, RowCount: e.catalog.RowCounts[key]}
		}
		if data, err := os.ReadFile(e.schemaPathFor(dbName, name)); err == nil {
			var schema TableSchema
			if json.Unmarshal(data, &schema) == nil {
				info.CreatedAt = schema.CreatedAt
			}
		}
		infos = append(infos, info)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })
	return infos, nil
}

func (e *PageStorageEngine) GetTableSchema(dbName, tableName string) (*TableSchema, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	t, err := e.getTableLocked(dbName, tableName, false)
	if err != nil {
		return nil, err
	}
	copied := *t.schema
	copied.Columns = append([]ColumnSchema(nil), t.schema.Columns...)
	return &copied, nil
}

// ── Subsystem accessors ──────────────────────────────────────────────────────

// CatalogManager returns the catalog manager subsystem for schema lookups.
func (e *PageStorageEngine) CatalogManager() *CatalogManager {
	return e.catalogMgr
}

// DML returns the DML executor subsystem for INSERT/UPDATE/DELETE operations.
func (e *PageStorageEngine) DML() *DMLExecutor {
	return e.dml
}

// DDL returns the DDL executor subsystem for CREATE/DROP TABLE operations.
func (e *PageStorageEngine) DDL() *DDLExecutor {
	return e.ddl
}

// GetRowLocks returns the row lock manager subsystem.
func (e *PageStorageEngine) GetRowLocks() interface{} {
	return nil
}
