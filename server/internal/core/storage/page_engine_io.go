package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"vaultdb/internal/core/index"
	"vaultdb/internal/core/storage/page"
	"vaultdb/internal/core/wal"
)

// readAheadPages is the number of pages to prefetch during sequential scans.
// 16 pages = 128 KB — amortizes syscall overhead without excessive memory pressure.
const readAheadPages = 16

// ── Scanning ────────────────────────────────────────────────────────────────

// pageIDAt converts a global page number to PageID (segment + page).
// tableID uniquely identifies the table in the buffer pool.
func pageIDAt(tableID uint32, global uint32) page.PageID {
	return page.PageID{
		TableID:   tableID,
		SegmentNo: uint16(global / page.PagesPerSegment),
		PageNo:    global % page.PagesPerSegment,
	}
}

func (t *pageTable) pageIDAt(global uint32) page.PageID {
	pid := pageIDAt(t.tableID, global)
	pid.HeapKey = t.heapKey
	return pid
}

// tableIDFromPath preserves the legacy disk hash. It is not unique.
func tableIDFromPath(path string) uint32 {
	h := uint32(2166136261) // FNV-1a offset basis
	for i := 0; i < len(path); i++ {
		h ^= uint32(path[i])
		h *= 16777619 // FNV-1a prime
	}
	if h == 0 {
		h = 1 // avoid zero ID
	}
	return h
}

// readVisits is optional and local to one synchronous read. Count tuple
// visits before visibility filtering, including work to build the position
// directory. Empty slots without a tuple never reach a scan visitor.
type readVisits struct{ slots uint64 }

func (v *readVisits) slot() {
	if v != nil {
		v.slots++
	}
}

type tupleVisitor func(pid page.PageID, pg *page.Page, slot uint16, createdTx, deletedTx uint64, row Row) (stop bool, err error)
type slotVisitor func(pid page.PageID, pg *page.Page, slot uint16, createdTx, deletedTx uint64, rawTuple []byte) (stop bool, err error)

// scanSlots iterates all raw tuple slots of a table without decoding them into []any Row.
func (e *PageStorageEngine) scanSlots(t *pageTable, visit slotVisitor) error {
	total, err := t.heap.PageCount()
	if err != nil {
		return err
	}
	if total == 0 {
		return nil
	}

	for g := uint32(0); g < total; g++ {
		pid := t.pageIDAt(g)
		pg, err := e.getPage(pid, t.heap, t.schema.Database, t.schema.Name)
		if err != nil {
			return err
		}
		h := pg.Header()
		var pruned, isDirty bool
		for slot := uint16(0); slot < h.NItems; slot++ {
			tuple := pg.GetTuple(slot)
			if len(tuple) < 16 {
				continue
			}
			if e.txMgr != nil {
				createdRaw := binary.LittleEndian.Uint64(tuple[0:8])
				cTx := createdRaw & TxIDMask
				if cTx != 0 && (createdRaw&xminCommittedFlag) == 0 {
					if e.txMgr.IsCommitted(cTx) {
						createdRaw |= xminCommittedFlag
					}
				}
				dTx := binary.LittleEndian.Uint64(tuple[8:16])
				dTxID := dTx & TxIDMask
				if dTxID != 0 && (createdRaw&xmaxCommittedFlag) == 0 {
					if e.txMgr.IsCommitted(dTxID) {
						createdRaw |= xmaxCommittedFlag
					}
				}
			}
			createdRaw := binary.LittleEndian.Uint64(tuple[0:8])
			deletedRaw := binary.LittleEndian.Uint64(tuple[8:16])
			stop, err := visit(pid, pg, slot, createdRaw, deletedRaw, tuple)
			if err != nil {
				e.unpinPage(pid, isDirty)
				return err
			}
			if stop {
				e.unpinPage(pid, isDirty)
				return nil
			}
		}
		if pruned {
			pg.Compact()
			isDirty = true
		}
		e.unpinPage(pid, isDirty)
	}
	return nil
}

func (e *PageStorageEngine) ensurePosDirectory(t *pageTable) ([]tupleAddress, error) {
	return e.ensurePosDirectoryObserved(t, nil)
}

func (e *PageStorageEngine) ensurePosDirectoryObserved(t *pageTable, visits *readVisits) ([]tupleAddress, error) {
	t.posMu.RLock()
	if t.posDirectoryValid && t.posDirectory != nil {
		dir := t.posDirectory
		t.posMu.RUnlock()
		return dir, nil
	}
	t.posMu.RUnlock()

	t.posMu.Lock()
	defer t.posMu.Unlock()
	if t.posDirectoryValid && t.posDirectory != nil {
		return t.posDirectory, nil
	}

	dir := make([]tupleAddress, 0, t.rowCount.Load())
	err := e.scanSlots(t, func(pid page.PageID, _ *page.Page, slot uint16, _, deletedTx uint64, _ []byte) (bool, error) {
		visits.slot()
		if deletedTx == 0 {
			dir = append(dir, addressOf(pid, slot))
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	t.posDirectory = dir
	t.posDirectoryValid = true
	return dir, nil
}

// scanTuples iterates all tuples of a table in page/slot order.
// During sequential scans, pages are prefetched ahead of time (read-ahead).
func (e *PageStorageEngine) scanTuples(t *pageTable, visit tupleVisitor) error {
	total, err := t.heap.PageCount()
	if err != nil {
		return err
	}
	if total == 0 {
		return nil
	}

	// Kick off initial read-ahead for the first batch of pages.
	var prefetchWg sync.WaitGroup
	startPrefetch := func(from uint32) {
		count := readAheadPages
		if int(from)+count > int(total) {
			count = int(total) - int(from)
		}
		if count <= 0 {
			return
		}
		pids := make([]page.PageID, count)
		for i := 0; i < count; i++ {
			pids[i] = t.pageIDAt(from + uint32(i))
		}
		prefetchWg.Add(1)
		go func() {
			defer prefetchWg.Done()
			e.bufPool.PrefetchPages(pids, t.heap)
		}()
	}
	startPrefetch(0)

	for g := uint32(0); g < total; g++ {
		pid := t.pageIDAt(g)
		pg, err := e.getPage(pid, t.heap, t.schema.Database, t.schema.Name)
		if err != nil {
			return err
		}
		h := pg.Header()
		var pruned, isDirty bool
		for slot := uint16(0); slot < h.NItems; slot++ {
			tuple := pg.GetTuple(slot)
			if tuple == nil {
				continue
			}
			if e.txMgr != nil {
				createdRaw := binary.LittleEndian.Uint64(tuple[0:8])
				cTx := createdRaw & TxIDMask
				if cTx != 0 && (createdRaw&xminCommittedFlag) == 0 {
					if e.txMgr.IsCommitted(cTx) {
						createdRaw |= xminCommittedFlag
					}
				}
				dTx := binary.LittleEndian.Uint64(tuple[8:16])
				dTxID := dTx & TxIDMask
				if dTxID != 0 && (createdRaw&xmaxCommittedFlag) == 0 {
					if e.txMgr.IsCommitted(dTxID) {
						createdRaw |= xmaxCommittedFlag
					}
				}
			}
			createdTx, deletedTx, row, err := decodePageTuple(tuple, t.schema)
			if err != nil {
				e.unpinPage(pid, isDirty)
				return err
			}
			stop, err := visit(pid, pg, slot, createdTx&TxIDMask, deletedTx&TxIDMask, row)
			if err != nil {
				e.unpinPage(pid, isDirty)
				return err
			}
			if stop {
				e.unpinPage(pid, isDirty)
				return nil
			}
		}
		if pruned {
			pg.Compact()
			isDirty = true
		}
		e.unpinPage(pid, isDirty)

		// Trigger read-ahead for the next batch when we approach the edge
		// of the currently prefetched window.
		nextGlobal := g + 1
		if nextGlobal < total && nextGlobal%readAheadPages == 0 {
			startPrefetch(nextGlobal)
		}
	}
	prefetchWg.Wait()
	return nil
}

type rawTupleVisitor func(pid page.PageID, pg *page.Page, slot uint16, createdTx, deletedTx uint64, rawTuple []byte) (bool, error)

func (e *PageStorageEngine) scanTuplesRaw(t *pageTable, visit rawTupleVisitor) error {
	total, err := t.heap.PageCount()
	if err != nil {
		return err
	}
	if total == 0 {
		return nil
	}

	var prefetchWg sync.WaitGroup
	startPrefetch := func(from uint32) {
		count := readAheadPages
		if int(from)+count > int(total) {
			count = int(total) - int(from)
		}
		if count <= 0 {
			return
		}
		pids := make([]page.PageID, count)
		for i := 0; i < count; i++ {
			pids[i] = t.pageIDAt(from + uint32(i))
		}
		prefetchWg.Add(1)
		go func() {
			defer prefetchWg.Done()
			e.bufPool.PrefetchPages(pids, t.heap)
		}()
	}
	startPrefetch(0)

	for g := uint32(0); g < total; g++ {
		pid := t.pageIDAt(g)
		pg, err := e.getPage(pid, t.heap, t.schema.Database, t.schema.Name)
		if err != nil {
			return err
		}
		h := pg.Header()
		var isDirty bool
		for slot := uint16(0); slot < h.NItems; slot++ {
			tuple := pg.GetTuple(slot)
			if len(tuple) < 16 {
				continue
			}
			if e.txMgr != nil {
				createdRaw := binary.LittleEndian.Uint64(tuple[0:8])
				cTx := createdRaw & TxIDMask
				if cTx != 0 && (createdRaw&xminCommittedFlag) == 0 {
					if e.txMgr.IsCommitted(cTx) {
						createdRaw |= xminCommittedFlag
					}
				}
				dTx := binary.LittleEndian.Uint64(tuple[8:16])
				dTxID := dTx & TxIDMask
				if dTxID != 0 && (createdRaw&xmaxCommittedFlag) == 0 {
					if e.txMgr.IsCommitted(dTxID) {
						createdRaw |= xmaxCommittedFlag
					}
				}
			}
			createdRaw := binary.LittleEndian.Uint64(tuple[0:8])
			deletedRaw := binary.LittleEndian.Uint64(tuple[8:16])
			stop, err := visit(pid, pg, slot, createdRaw, deletedRaw, tuple)
			if err != nil {
				e.unpinPage(pid, isDirty)
				return err
			}
			if stop {
				e.unpinPage(pid, isDirty)
				return nil
			}
		}

		e.unpinPage(pid, isDirty)

		nextGlobal := g + 1
		if nextGlobal < total && nextGlobal%readAheadPages == 0 {
			startPrefetch(nextGlobal)
		}
	}
	prefetchWg.Wait()
	return nil
}

// ── Writing ─────────────────────────────────────────────────────────────────

// appendTuplesLocked is shared by INSERT and UPDATE. Once an insert record
// reaches the WAL, recovery expects its slot to remain reserved.
func (e *PageStorageEngine) appendTuplesLocked(t *pageTable, tuples [][]byte, txID uint64) ([]tupleAddress, error) {
	slots := make([]tupleAddress, 0, len(tuples))
	// Cache page count — avoid syscall per tuple in batch inserts.
	cachedPageCount, err := t.heap.PageCount()
	if err != nil {
		return nil, err
	}

	for _, tuple := range tuples {
		var pid page.PageID
		var pg *page.Page
		havePage := false
		pageLocked := false

		if cachedPageCount > 0 {
			pid = t.pageIDAt(cachedPageCount - 1)
			e.pageLock.LockPage(pid)
			pg, err = e.getPage(pid, t.heap, t.schema.Database, t.schema.Name)
			if err != nil {
				e.pageLock.UnlockPageWrite(pid)
				return nil, err
			}
			havePage = true
			pageLocked = true
		}

		for {
			freshPage := false
			if !havePage {
				newPid, newPg, err := t.heap.AllocatePage(page.PageTypeHeap)
				if err != nil {
					return nil, err
				}
				newPid.TableID, newPid.HeapKey = t.tableID, t.heapKey
				if err := e.bufPool.CachePage(newPid, newPg, t.heap, t.schema.Database, t.schema.Name); err != nil {
					return nil, err
				}
				pid, pg, havePage = newPid, newPg, true
				cachedPageCount++
				freshPage = true
			}

			if !pageLocked {
				e.pageLock.LockPage(pid)
			}
			pageLocked = true
			before := *pg
			slot, err := pg.InsertTuple(tuple)
			if err == nil {
				var lsn uint64
				if e.wal != nil {
					payload := wal.WALPageInsertPayload{
						DB:        t.schema.Database,
						Table:     t.schema.Name,
						SegmentNo: pid.SegmentNo,
						PageNo:    pid.PageNo,
						SlotNo:    slot,
						XID:       txID,
						TupleData: tuple,
					}
					lsn, err = e.wal.AppendWithTx(txID, wal.OpPageInsert, payload)
					if err != nil {
						if errors.Is(err, wal.ErrAppendSync) {
							// Reserve the logged slot until its WAL is retired.
							binary.LittleEndian.PutUint64(pg.GetTuple(slot)[8:16], txID)
							e.bufPool.UnpinPageDirty(pid, txID)
						} else {
							*pg = before
							e.bufPool.UnpinPage(pid, false)
						}
						e.pageLock.UnlockPageWrite(pid)
						return nil, fmt.Errorf("wal insert: %w", err)
					}
				}

				slots = append(slots, addressOf(pid, slot))
				e.bufPool.UnpinPageDirty(pid, lsn)
				e.pageLock.UnlockPageWrite(pid)
				pageLocked = false
				havePage = false
				break
			}
			e.pageLock.UnlockPageWrite(pid)
			pageLocked = false

			if havePage {
				e.bufPool.UnpinPage(pid, false)
			}
			havePage = false

			if freshPage {
				return nil, fmt.Errorf("tuple too large to fit on a page (%d bytes > %d usable)",
					len(tuple), page.PageSize-page.PageHeaderSize-page.ItemPointerSize)
			}
		}
	}

	return slots, nil
}

func (e *PageStorageEngine) InsertRows(dbName, tableName string, rows []Row) (int, error) {
	return e.autoWrite(func(s StorageEngine) (int, error) { return s.InsertRows(dbName, tableName, rows) })
}

func (b *writeBatch) InsertRows(dbName, tableName string, rows []Row) (int, error) {
	if err := b.touch(dbName, tableName); err != nil {
		return 0, err
	}
	e, txID := b.PageStorageEngine, b.xid

	return e.insertRowsInternal(dbName, tableName, txID, rows, true)
}

// InsertRowsUncommitted inserts rows into the table under a new atomic txID and writes OpPageInsert
// records to WAL without issuing OpCommit. Used for testing active in-flight uncommitted transaction recovery.
func (e *PageStorageEngine) InsertRowsUncommitted(dbName, tableName string, rows []Row) (int, error) {
	e.checkpointMu.RLock()
	defer e.checkpointMu.RUnlock()
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	return e.insertRowsInternal(dbName, tableName, e.nextTxID(), rows, false)
}

func (e *PageStorageEngine) insertRowsInternal(dbName, tableName string, txID uint64, rows []Row, trackIndexCoverage bool) (int, error) {
	// Get table reference (releases e.mu)
	t, err := e.getTableForWrite(dbName, tableName)
	if err != nil {
		return 0, err
	}
	insertLockReleased := false
	defer func() {
		if !insertLockReleased {
			insertLockReleased = true
			t.mu.Unlock()
		}
	}()

	// A per-column index cannot determine uniqueness of a composite key.
	// Use a single index only when it represents the complete primary key.
	var primary []int
	for i, col := range t.schema.Columns {
		if col.PrimaryKey {
			primary = append(primary, i)
		}
	}
	var pkIndex index.Index
	existingPKs := make(map[string]bool)
	if len(primary) == 1 {
		pkIndex, _ = e.findIndexForColumn(dbName, tableName, t.schema.Columns[primary[0]].Name)
	}
	if len(primary) > 0 && pkIndex == nil {
		if err := e.scanTuples(t, func(_ page.PageID, _ *page.Page, _ uint16, _, deleted uint64, row Row) (bool, error) {
			if deleted == 0 {
				existingPKs[UniqueRowKey(row, primary)] = true
			}
			return false, nil
		}); err != nil {
			return 0, err
		}
	}

	indexes := e.getOrCreateIndexManager(dbName, tableName).All()
	var indexedRows []Row
	if len(indexes) != 0 {
		indexedRows = make([]Row, 0, len(rows))
	}
	tuples := make([][]byte, 0, len(rows))
	for _, row := range rows {
		normalized := make(Row, len(t.schema.Columns))
		for i := range t.schema.Columns {
			var val Value
			if i < len(row) {
				val = row[i]
			}
			n, err := normalizeValue(val, t.schema.Columns[i])
			if err != nil {
				return 0, fmt.Errorf("column '%s': %w", t.schema.Columns[i].Name, err)
			}
			normalized[i] = n
		}

		if len(primary) > 0 {
			key := UniqueRowKey(normalized, primary)
			if key == "" {
				return 0, fmt.Errorf("NOT NULL constraint failed for primary key")
			}
			if pkIndex != nil {
				if _, found := pkIndex.Lookup(fmt.Sprint(normalized[primary[0]])); found {
					return 0, fmt.Errorf("duplicate primary key value: %v", normalized[primary[0]])
				}
			}
			if existingPKs[key] {
				return 0, fmt.Errorf("duplicate primary key value")
			}
			existingPKs[key] = true
		}

		tuple, err := encodePageTuple(txID, 0, normalized)
		if err != nil {
			return 0, err
		}
		tuples = append(tuples, tuple)
		if indexedRows != nil {
			indexedRows = append(indexedRows, normalized)
		}
	}

	slots, err := e.appendTuplesLocked(t, tuples, txID)
	if err != nil {
		return 0, err
	}
	t.posMu.Lock()
	if t.posDirectoryValid && t.posDirectory != nil {
		t.posDirectory = append(t.posDirectory, slots...)
	}
	t.posMu.Unlock()

	insertLockReleased = true
	t.mu.Unlock()

	key := dbName + "/" + tableName

	// Update per-table atomic counters (no lock needed).
	t.rowCount.Add(int64(len(rows)))
	t.lastTxID.Store(txID)

	// Sync catalog under e.mu for persistence.
	e.mu.Lock()
	e.catalog.CurrentTxID = txID
	e.catalog.LastModified[key] = txID
	e.catalog.RowCounts[key] = int(t.rowCount.Load())
	startPos := e.catalog.RowCounts[key] - len(rows)
	e.catalog.TxTimes = append(e.catalog.TxTimes, pageTxStamp{
		TxID:      txID,
		Timestamp: time.Now(),
	})
	if len(e.catalog.TxTimes) > maxTxTimesEntries {
		e.catalog.TxTimes = e.catalog.TxTimes[len(e.catalog.TxTimes)-keepTxTimesEntries:]
	}
	e.markCatalogDirty()
	e.mu.Unlock()

	e.updateIndexesOnInsert(indexes, indexedRows, startPos, trackIndexCoverage)

	return len(rows), nil
}

// mutateRows marks versions as deleted and (for UPDATE) appends new versions.
func (e *PageStorageEngine) mutateRows(txID uint64, dbName, tableName string, indices []int, updates map[string]Value, isDelete bool) (int, error) {

	var t *pageTable
	var err error

	// Bulk operation: fall back to table-level write lock.
	t, err = e.getTableForWrite(dbName, tableName)
	if err != nil {
		return 0, err
	}

	mutateLockReleased := false
	defer func() {
		if !mutateLockReleased {
			mutateLockReleased = true
			t.mu.Unlock()
		}
	}()
	colIndex := make(map[string]int, len(t.schema.Columns))
	for i, col := range t.schema.Columns {
		colIndex[strings.ToLower(col.Name)] = i
	}

	var newVersions [][]byte
	affected := 0
	dir, err := e.ensurePosDirectory(t)
	if err != nil {
		return 0, err
	}
	type locatedTuple struct {
		pid  page.PageID
		slot uint16
		row  Row
	}
	located := make([]locatedTuple, 0, len(indices))
	seen := make(map[int]bool, len(indices))
	for _, idx := range indices {
		if idx < 0 || idx >= len(dir) || seen[idx] {
			continue
		}
		seen[idx] = true
		loc := dir[idx].resolve(t)
		pg, err := e.getPage(loc.PID, t.heap, dbName, tableName)
		if err != nil {
			return 0, err
		}
		_, _, row, err := DecodeRow(pg.GetTuple(loc.Slot), t.schema)
		e.unpinPage(loc.PID, false)
		if err != nil {
			return 0, err
		}
		located = append(located, locatedTuple{pid: loc.PID, slot: loc.Slot, row: row})
	}
	// WAL recording using collected data.
	if e.wal != nil {
		for _, loc := range located {
			payload := wal.WALPageDeletePayload{
				DB:        dbName,
				Table:     tableName,
				SegmentNo: loc.pid.SegmentNo,
				PageNo:    loc.pid.PageNo,
				SlotNo:    loc.slot,
				XMax:      txID,
			}
			if _, err := e.wal.AppendWithTx(txID, wal.OpPageDelete, payload); err != nil {
				return 0, fmt.Errorf("wal delete: %w", err)
			}
		}
	}

	// Apply mutations using collected data.
	for _, loc := range located {
		pg, err := e.getPage(loc.pid, t.heap, dbName, tableName)
		if err != nil {
			return 0, err
		}

		// Mark old tuple as deleted.
		tuple := pg.GetTuple(loc.slot)
		binary.LittleEndian.PutUint64(tuple[8:16], txID)

		if !isDelete {
			newRow := append(Row(nil), loc.row...)
			for name, val := range updates {
				idx, ok := colIndex[strings.ToLower(name)]
				if !ok {
					e.bufPool.UnpinPageDirty(loc.pid, 0)
					return 0, fmt.Errorf("column '%s' does not exist", name)
				}
				n, err := normalizeValue(val, t.schema.Columns[idx])
				if err != nil {
					e.bufPool.UnpinPageDirty(loc.pid, 0)
					return 0, fmt.Errorf("column '%s': %w", name, err)
				}
				newRow[idx] = n
			}
			encoded, err := encodePageTuple(txID, 0, newRow)
			if err != nil {
				e.bufPool.UnpinPageDirty(loc.pid, 0)
				return 0, err
			}
			newVersions = append(newVersions, encoded)
		}

		affected++
		e.bufPool.UnpinPageDirty(loc.pid, 0)
	}

	if len(newVersions) > 0 {
		if _, err := e.appendTuplesLocked(t, newVersions, txID); err != nil {
			return 0, err
		}
	}
	if isDelete {
		t.rowCount.Add(-int64(affected))
	}
	if affected > 0 {
		t.invalidatePosDirectory()
		if len(e.getOrCreateIndexManager(dbName, tableName).All()) > 0 {
			if err := e.rebuildPositions(t); err != nil {
				return 0, err
			}
		}
	}
	mutateLockReleased = true
	t.mu.Unlock()

	key := dbName + "/" + tableName

	// Update per-table atomic counters.
	t.lastTxID.Store(txID)
	// Sync catalog under e.mu for persistence.
	e.mu.Lock()
	e.catalog.CurrentTxID = txID
	e.catalog.LastModified[key] = txID
	e.catalog.RowCounts[key] = int(t.rowCount.Load())
	e.catalog.TxTimes = append(e.catalog.TxTimes, pageTxStamp{
		TxID:      txID,
		Timestamp: time.Now(),
	})
	if len(e.catalog.TxTimes) > maxTxTimesEntries {
		e.catalog.TxTimes = e.catalog.TxTimes[len(e.catalog.TxTimes)-keepTxTimesEntries:]
	}
	e.markCatalogDirty()
	e.mu.Unlock()

	return affected, nil
}

func (e *PageStorageEngine) UpdateRows(dbName, tableName string, indices []int, updates map[string]Value) (int, error) {
	return e.autoWrite(func(s StorageEngine) (int, error) { return s.UpdateRows(dbName, tableName, indices, updates) })
}

func (b *writeBatch) UpdateRows(dbName, tableName string, indices []int, updates map[string]Value) (int, error) {
	if err := b.touch(dbName, tableName); err != nil {
		return 0, err
	}
	e, txID := b.PageStorageEngine, b.xid

	return e.mutateRows(txID, dbName, tableName, indices, updates, false)
}

// UpdateRowsDirect replaces rows at given indices with pre-computed new values.
// Used when assignment expressions reference columns (e.g., SET amount = amount - 100).
func (e *PageStorageEngine) UpdateRowsDirect(dbName, tableName string, indices []int, newValues []Row) (int, error) {
	return e.autoWrite(func(s StorageEngine) (int, error) { return s.UpdateRowsDirect(dbName, tableName, indices, newValues) })
}

func (b *writeBatch) UpdateRowsDirect(dbName, tableName string, indices []int, newValues []Row) (int, error) {
	if err := b.touch(dbName, tableName); err != nil {
		return 0, err
	}
	e, txID := b.PageStorageEngine, b.xid

	t, err := e.getTableForWrite(dbName, tableName)
	if err != nil {
		return 0, err
	}
	mutateLockReleased := false
	defer func() {
		if !mutateLockReleased {
			mutateLockReleased = true
			t.mu.Unlock()
		}
	}()

	if len(indices) != len(newValues) {
		return 0, fmt.Errorf("expected %d updated rows, got %d", len(indices), len(newValues))
	}
	dir, err := e.ensurePosDirectory(t)
	if err != nil {
		return 0, err
	}
	type locatedTuple struct {
		pid  page.PageID
		slot uint16
	}
	located := make([]locatedTuple, 0, len(indices))
	newVersions := make([][]byte, 0, len(indices))
	seen := make(map[int]bool, len(indices))
	for i, idx := range indices {
		if idx < 0 || idx >= len(dir) || seen[idx] {
			continue
		}
		seen[idx] = true
		encoded, err := encodePageTuple(txID, 0, newValues[i])
		if err != nil {
			return 0, err
		}
		newVersions = append(newVersions, encoded)
		loc := dir[idx].resolve(t)
		located = append(located, locatedTuple{pid: loc.PID, slot: loc.Slot})
	}
	affected := len(located)
	if e.wal != nil {
		for _, loc := range located {
			payload := wal.WALPageDeletePayload{
				DB:        dbName,
				Table:     tableName,
				SegmentNo: loc.pid.SegmentNo,
				PageNo:    loc.pid.PageNo,
				SlotNo:    loc.slot,
				XMax:      txID,
			}
			if _, err := e.wal.AppendWithTx(txID, wal.OpPageDelete, payload); err != nil {
				return 0, fmt.Errorf("wal delete: %w", err)
			}
		}
	}

	for _, loc := range located {
		pg, err := e.getPage(loc.pid, t.heap, dbName, tableName)
		if err != nil {
			return 0, err
		}
		binary.LittleEndian.PutUint64(pg.GetTuple(loc.slot)[8:16], txID)
		e.bufPool.UnpinPageDirty(loc.pid, 0)
	}
	if len(newVersions) > 0 {
		if _, err := e.appendTuplesLocked(t, newVersions, txID); err != nil {
			return 0, err
		}
	}
	if affected > 0 {
		t.invalidatePosDirectory()
		if len(e.getOrCreateIndexManager(dbName, tableName).All()) > 0 {
			if err := e.rebuildPositions(t); err != nil {
				return 0, err
			}
		}
	}
	mutateLockReleased = true
	t.mu.Unlock()

	key := dbName + "/" + tableName

	// Update per-table atomic counter.
	t.lastTxID.Store(txID)

	// Sync catalog under e.mu for persistence.
	e.mu.Lock()
	e.catalog.CurrentTxID = txID
	e.catalog.LastModified[key] = txID
	e.catalog.TxTimes = append(e.catalog.TxTimes, pageTxStamp{
		TxID:      txID,
		Timestamp: time.Now(),
	})
	if len(e.catalog.TxTimes) > maxTxTimesEntries {
		e.catalog.TxTimes = e.catalog.TxTimes[len(e.catalog.TxTimes)-keepTxTimesEntries:]
	}
	e.markCatalogDirty()
	e.mu.Unlock()

	return affected, nil
}

func (e *PageStorageEngine) DeleteRows(dbName, tableName string, indices []int) (int, error) {
	return e.autoWrite(func(s StorageEngine) (int, error) { return s.DeleteRows(dbName, tableName, indices) })
}

func (b *writeBatch) DeleteRows(dbName, tableName string, indices []int) (int, error) {
	if err := b.touch(dbName, tableName); err != nil {
		return 0, err
	}
	e, txID := b.PageStorageEngine, b.xid

	return e.mutateRows(txID, dbName, tableName, indices, nil, true)
}

// TruncateTable uses the same physical transaction as DELETE. Retaining
// versions keeps snapshots valid and avoids discarding slots still in the WAL.
func (e *PageStorageEngine) TruncateTable(dbName, tableName string) error {
	return AtomicWrite(e, 0, false, nil, func(store StorageEngine) error {
		return store.TruncateTable(dbName, tableName)
	})
}

func (b *writeBatch) TruncateTable(dbName, tableName string) error {
	_, err := b.DeleteRowsVM(dbName, tableName, nil, nil, nil)
	return err
}

// readDirFilenames returns just the filenames in a directory.
func readDirFilenames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names, nil
}

// removeFile removes a single file.
func removeFile(path string) error {
	return os.Remove(path)
}

// ── Reading ─────────────────────────────────────────────────────────────────

// readRows returns rows visible at the given physical commit boundary.
func (e *PageStorageEngine) readRows(dbName, tableName string, asOf uint64) ([]Row, error) {
	return e.readRowsVMLock(dbName, tableName, asOf, nil, 0, LockModeNone)
}

func (e *PageStorageEngine) readRowsVM(dbName, tableName string, asOf uint64, predicate func(rawTuple []byte) (bool, error)) ([]Row, error) {
	return e.readRowsVMLock(dbName, tableName, asOf, predicate, 0, LockModeNone)
}

// Storage XIDs are allocated in publication order and are independent of
// the logical session transaction IDs in Manager.ActiveTxs.
func (e *PageStorageEngine) visibleAt(createdTx, deletedTx, boundary uint64) bool {
	xmin := createdTx & TxIDMask
	xmax := deletedTx & TxIDMask
	if xmin > boundary || (e.txMgr != nil && e.txMgr.IsAborted(xmin)) {
		return false
	}
	return xmax == 0 || xmax > boundary || (e.txMgr != nil && e.txMgr.IsAborted(xmax))
}

func (e *PageStorageEngine) SelectRows(dbName, tableName string) ([]Row, error) {
	return e.readRows(dbName, tableName, 0)
}

func (e *PageStorageEngine) ReleaseRowLocks(txID uint64) {
	if e.rowLock != nil {
		e.rowLock.ReleaseAll(txID)
	}
}

func (e *PageStorageEngine) SelectForUpdateVM(dbName, tableName string, predicate func(rawTuple []byte) (bool, error), txID uint64, mode LockMode) ([]Row, error) {
	return e.readRowsVMLock(dbName, tableName, 0, predicate, txID, mode)
}

// SelectForUpdateAt locks the matching physical versions in a retained snapshot.
func (e *PageStorageEngine) SelectForUpdateAt(dbName, tableName string, predicate func(rawTuple []byte) (bool, error), txID, boundary uint64, mode LockMode) ([]Row, error) {
	if boundary == 0 {
		return nil, nil
	}
	return e.readRowsVMLock(dbName, tableName, boundary, predicate, txID, mode)
}

func (e *PageStorageEngine) readRowsVMLock(dbName, tableName string, asOf uint64, predicate func(rawTuple []byte) (bool, error), lockTxID uint64, mode LockMode) ([]Row, error) {
	return e.readRowsObserved(dbName, tableName, asOf, predicate, lockTxID, mode, nil)
}

func (e *PageStorageEngine) readRowsObserved(dbName, tableName string, asOf uint64, predicate func(rawTuple []byte) (bool, error), lockTxID uint64, mode LockMode, visits *readVisits) ([]Row, error) {
	t, err := e.getTableForRead(dbName, tableName)
	if err != nil {
		return nil, err
	}
	defer t.mu.RUnlock()

	boundary := asOf
	if boundary == 0 {
		boundary = e.txCounter.Load()
	}
	rows := []Row{}
	err = e.scanTuplesRaw(t, func(pid page.PageID, _ *page.Page, slot uint16, createdTx, deletedTx uint64, rawTuple []byte) (bool, error) {
		visits.slot()
		if !e.visibleAt(createdTx, deletedTx, boundary) {
			return false, nil
		}
		if predicate != nil {
			match, err := predicate(rawTuple)
			if err != nil || !match {
				return false, nil
			}
		}
		_, _, row, err := DecodeRow(rawTuple, t.schema)
		if err != nil {
			return false, err
		}
		if mode != LockModeNone && e.rowLock != nil && lockTxID > 0 {
			key := fmt.Sprintf("%s/%s/%d/%d", dbName, tableName, pid, slot)
			if !e.rowLock.TryAcquire(key, lockTxID, mode) {
				return false, fmt.Errorf("transaction conflict: row lock unavailable")
			}
		}
		rows = append(rows, row)
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (e *PageStorageEngine) SelectRowsVM(dbName, tableName string, predicate func(rawTuple []byte) (bool, error)) ([]Row, error) {
	return e.readRowsVM(dbName, tableName, 0, predicate)
}

func (e *PageStorageEngine) ReadCurrentRows(dbName, tableName string) ([]Row, error) {
	return e.readRows(dbName, tableName, 0)
}

// ReadSampleRows reads up to limit rows from a table.
// Uses a page-by-page scan with early termination when the limit is reached.
func (e *PageStorageEngine) ReadSampleRows(dbName, tableName string, limit int) ([]Row, error) {
	return e.readSampleObserved(dbName, tableName, limit, nil)
}

func (e *PageStorageEngine) readSampleObserved(dbName, tableName string, limit int, visits *readVisits) ([]Row, error) {
	if limit <= 0 {
		return nil, nil
	}
	t, err := e.getTableForRead(dbName, tableName)
	if err != nil {
		return nil, err
	}
	defer t.mu.RUnlock()

	rows := make([]Row, 0, limit)
	err = e.scanTuples(t, func(_ page.PageID, _ *page.Page, _ uint16, createdTx, deletedTx uint64, row Row) (bool, error) {
		visits.slot()
		xminCommitted := (createdTx & xminCommittedFlag) != 0
		createdTx = createdTx & TxIDMask
		deletedTx = deletedTx & TxIDMask
		if deletedTx == 0 {
			if !xminCommitted && e.txMgr != nil && !e.txMgr.IsCommitted(createdTx) {
				return false, nil
			}
			rows = append(rows, row)
			if len(rows) >= limit {
				return true, nil // stop early
			}
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (e *PageStorageEngine) ReadRowsAsOf(dbName, tableName string, txID uint64) ([]Row, error) {
	return e.readRows(dbName, tableName, txID)
}

func (e *PageStorageEngine) ReadRowsByPositions(dbName, tableName string, positions []int) ([]Row, error) {
	return e.readPositionsObserved(dbName, tableName, positions, nil)
}

func (e *PageStorageEngine) readPositionsObserved(dbName, tableName string, positions []int, visits *readVisits) ([]Row, error) {
	if len(positions) == 0 {
		return nil, nil
	}

	e.mu.RLock()
	t, err := e.getTableLocked(dbName, tableName, false)
	if err != nil {
		e.mu.RUnlock()
		return nil, err
	}

	if dir, errDir := e.ensurePosDirectoryObserved(t, visits); errDir == nil && dir != nil {
		result := make([]Row, 0, len(positions))
		for _, p := range positions {
			if p >= 0 && p < len(dir) {
				loc := dir[p].resolve(t)
				pg, errPg := e.getPage(loc.PID, t.heap, dbName, tableName)
				if errPg == nil {
					visits.slot()
					tuple := pg.GetTuple(loc.Slot)
					if len(tuple) >= 16 {
						deletedTx := binary.LittleEndian.Uint64(tuple[8:16])
						if deletedTx == 0 {
							_, _, row, errRow := DecodeRow(tuple, t.schema)
							if errRow == nil {
								result = append(result, row)
							}
						}
					}
					e.unpinPage(loc.PID, false)
				}
			}
		}
		e.mu.RUnlock()
		return result, nil
	}

	posSet := make(map[int]bool, len(positions))
	for _, p := range positions {
		posSet[p] = true
	}

	result := make([]Row, 0, len(positions))
	rowIdx := 0

	err = e.scanSlots(t, func(pid page.PageID, _ *page.Page, slot uint16, createdTx, deletedTx uint64, rawTuple []byte) (bool, error) {
		visits.slot()
		if deletedTx != 0 {
			return false, nil
		}
		if posSet[rowIdx] {
			_, _, row, errRow := DecodeRow(rawTuple, t.schema)
			if errRow != nil {
				return false, errRow
			}
			result = append(result, row)
			delete(posSet, rowIdx)
		}
		rowIdx++
		if len(posSet) == 0 {
			return true, nil
		}
		return false, nil
	})
	e.mu.RUnlock()

	if err != nil {
		return nil, err
	}
	return result, nil
}

func (e *PageStorageEngine) CountRows(dbName, tableName string) (int, error) {
	key := dbName + "/" + tableName

	// Try per-table atomic counter first (lock-free).
	e.mu.RLock()
	t, ok := e.tables[key]
	e.mu.RUnlock()
	if ok {
		return int(t.rowCount.Load()), nil
	}

	// Fallback to catalog.
	e.mu.RLock()
	count, ok := e.catalog.RowCounts[key]
	e.mu.RUnlock()
	if !ok {
		return 0, fmt.Errorf("table '%s' not found in database '%s'", tableName, dbName)
	}
	return count, nil
}

func (e *PageStorageEngine) TxIDAtTimestamp(dbName, ts string) (uint64, error) {
	target, err := parseTimestampFlexible(ts)
	if err != nil {
		return 0, fmt.Errorf("invalid timestamp %q: %w", ts, err)
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	var maxTx uint64
	for _, stamp := range e.catalog.TxTimes {
		if (stamp.Timestamp.Equal(target) || stamp.Timestamp.Before(target)) && stamp.TxID > maxTx {
			maxTx = stamp.TxID
		}
	}
	return maxTx, nil
}

func (e *PageStorageEngine) RowHistory(dbName, tableName string, pkValue interface{}) ([]VersionedRow, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	t, err := e.getTableLocked(dbName, tableName, false)
	if err != nil {
		return nil, err
	}
	if len(t.schema.Columns) == 0 {
		return []VersionedRow{}, nil
	}

	pk, err := normalizeValue(pkValue, t.schema.Columns[0])
	if err != nil {
		return nil, err
	}

	history := []VersionedRow{}
	err = e.scanTuples(t, func(_ page.PageID, _ *page.Page, _ uint16, createdTx, deletedTx uint64, row Row) (bool, error) {
		if len(row) > 0 && valuesEqual(row[0], pk) {
			history = append(history, VersionedRow{CreatedTx: createdTx, DeletedTx: deletedTx, Data: row})
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return history, nil
}

func (e *PageStorageEngine) AllRowHistory(dbName, tableName string) ([]VersionedRow, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	t, err := e.getTableLocked(dbName, tableName, false)
	if err != nil {
		return nil, err
	}
	if len(t.schema.Columns) == 0 {
		return []VersionedRow{}, nil
	}

	history := []VersionedRow{}
	err = e.scanTuples(t, func(_ page.PageID, _ *page.Page, _ uint16, createdTx, deletedTx uint64, row Row) (bool, error) {
		history = append(history, VersionedRow{CreatedTx: createdTx, DeletedTx: deletedTx, Data: row})
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return history, nil
}

type mutationTarget struct {
	PageSlot
	rowIdx int
	row    Row
}

func (e *PageStorageEngine) copyMutationTuple(t *pageTable, dbName, tableName string, loc PageSlot) ([]byte, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	pg, err := e.getPage(loc.PID, t.heap, dbName, tableName)
	if err != nil {
		return nil, err
	}
	defer e.unpinPage(loc.PID, false)
	raw := pg.GetTuple(loc.Slot)
	if len(raw) < 16 || binary.LittleEndian.Uint64(raw[8:]) != 0 {
		return nil, nil
	}
	return append([]byte(nil), raw...), nil
}

func (e *PageStorageEngine) collectMutationTargets(t *pageTable, dbName, tableName string, positions []int, matchFn func([]byte) (bool, error)) ([]mutationTarget, error) {
	// The write batch keeps live row positions stable across predicate calls.
	// Release the table lock and page pin before calling SQL, which may read
	// this same table and must see its rows before the mutation.
	t.mu.RLock()
	dir, err := e.ensurePosDirectory(t)
	schema := t.schema
	t.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	count := len(dir)
	if positions != nil {
		count = len(positions)
	}
	var targets []mutationTarget
	for i := 0; i < count; i++ {
		idx := i
		if positions != nil {
			idx = positions[i]
			if idx < 0 || idx >= len(dir) {
				continue
			}
		}
		loc := dir[idx].resolve(t)
		raw, err := e.copyMutationTuple(t, dbName, tableName, loc)
		if err != nil {
			return nil, err
		}
		if raw == nil {
			continue
		}
		if matchFn != nil {
			match, err := matchFn(raw)
			if err != nil {
				return nil, err
			}
			if !match {
				continue
			}
		}
		_, _, row, err := DecodeRow(raw, schema)
		if err != nil {
			return nil, err
		}
		targets = append(targets, mutationTarget{PageSlot: loc, rowIdx: idx, row: row})
	}
	return targets, nil
}

func (e *PageStorageEngine) UpdateRowsVM(dbName, tableName string, positions []int, matchFn func(rawTuple []byte) (bool, error), updateFn func(Row) (Row, error), validateFn func([]int, []Row) error) (int, error) {
	return e.autoWrite(func(s StorageEngine) (int, error) {
		return s.UpdateRowsVM(dbName, tableName, positions, matchFn, updateFn, validateFn)
	})
}

func (b *writeBatch) UpdateRowsVM(dbName, tableName string, positions []int, matchFn func(rawTuple []byte) (bool, error), updateFn func(Row) (Row, error), validateFn func([]int, []Row) error) (int, error) {
	if err := b.touch(dbName, tableName); err != nil {
		return 0, err
	}
	e, txID := b.PageStorageEngine, b.xid

	t := b.touched[dbName+"/"+tableName]
	located, err := e.collectMutationTargets(t, dbName, tableName, positions, matchFn)
	if err != nil {
		return 0, err
	}
	if len(located) == 0 {
		return 0, nil
	}

	newVersions := make([][]byte, 0, len(located))
	newRows := make([]Row, 0, len(located))
	indices := make([]int, 0, len(located))

	for _, loc := range located {
		nv, errUpd := updateFn(loc.row)
		if errUpd != nil {
			return 0, errUpd
		}
		encoded, errEnc := encodePageTuple(txID, 0, nv)
		if errEnc != nil {
			return 0, errEnc
		}
		newVersions = append(newVersions, encoded)
		newRows = append(newRows, nv)
		indices = append(indices, loc.rowIdx)
	}

	if validateFn != nil {
		if err := validateFn(indices, newRows); err != nil {
			return 0, err
		}
	}

	t.mu.Lock()
	mutateLockReleased := false
	defer func() {
		if !mutateLockReleased {
			t.mu.Unlock()
		}
	}()
	if e.wal != nil {
		for _, loc := range located {
			payload := wal.WALPageDeletePayload{
				DB:        dbName,
				Table:     tableName,
				SegmentNo: loc.PID.SegmentNo,
				PageNo:    loc.PID.PageNo,
				SlotNo:    loc.Slot,
				XMax:      txID,
			}
			if _, err := e.wal.AppendWithTx(txID, wal.OpPageDelete, payload); err != nil {
				return 0, fmt.Errorf("wal delete: %w", err)
			}
		}
	}

	for _, loc := range located {
		pg, errPg := e.getPage(loc.PID, t.heap, dbName, tableName)
		if errPg != nil {
			return 0, errPg
		}

		tuple := pg.GetTuple(loc.Slot)
		binary.LittleEndian.PutUint64(tuple[8:16], txID)
		e.bufPool.UnpinPageDirty(loc.PID, 0)
	}

	if _, err := e.appendTuplesLocked(t, newVersions, txID); err != nil {
		return 0, err
	}
	t.invalidatePosDirectory()
	if len(e.getOrCreateIndexManager(dbName, tableName).All()) > 0 {
		if err := e.rebuildPositions(t); err != nil {
			return 0, err
		}
	}
	mutateLockReleased = true
	t.mu.Unlock()

	key := dbName + "/" + tableName
	t.lastTxID.Store(txID)

	e.mu.Lock()
	e.catalog.CurrentTxID = txID
	e.catalog.LastModified[key] = txID
	e.catalog.TxTimes = append(e.catalog.TxTimes, pageTxStamp{
		TxID:      txID,
		Timestamp: time.Now(),
	})
	if len(e.catalog.TxTimes) > maxTxTimesEntries {
		e.catalog.TxTimes = e.catalog.TxTimes[len(e.catalog.TxTimes)-keepTxTimesEntries:]
	}
	e.markCatalogDirty()
	e.mu.Unlock()

	return len(located), nil
}

func (e *PageStorageEngine) DeleteRowsVM(dbName, tableName string, positions []int, predicate func(rawTuple []byte) (bool, error), preDelete func(indices []int, rows []Row) error) (int, error) {
	return e.autoWrite(func(s StorageEngine) (int, error) {
		return s.DeleteRowsVM(dbName, tableName, positions, predicate, preDelete)
	})
}

func (b *writeBatch) DeleteRowsVM(dbName, tableName string, positions []int, predicate func(rawTuple []byte) (bool, error), preDelete func(indices []int, rows []Row) error) (int, error) {
	if err := b.touch(dbName, tableName); err != nil {
		return 0, err
	}
	e, txID := b.PageStorageEngine, b.xid

	t := b.touched[dbName+"/"+tableName]
	located, err := e.collectMutationTargets(t, dbName, tableName, positions, predicate)
	if err != nil {
		return 0, err
	}
	if len(located) == 0 {
		return 0, nil
	}

	if preDelete != nil {
		indices := make([]int, 0, len(located))
		rows := make([]Row, 0, len(located))
		for _, loc := range located {
			indices = append(indices, loc.rowIdx)
			rows = append(rows, loc.row)
		}
		if err := preDelete(indices, rows); err != nil {
			return 0, err
		}
	}

	t.mu.Lock()
	mutateLockReleased := false
	defer func() {
		if !mutateLockReleased {
			t.mu.Unlock()
		}
	}()
	if e.wal != nil {
		for _, loc := range located {
			payload := wal.WALPageDeletePayload{
				DB:        dbName,
				Table:     tableName,
				SegmentNo: loc.PID.SegmentNo,
				PageNo:    loc.PID.PageNo,
				SlotNo:    loc.Slot,
				XMax:      txID,
			}
			if _, err := e.wal.AppendWithTx(txID, wal.OpPageDelete, payload); err != nil {
				return 0, fmt.Errorf("wal delete: %w", err)
			}
		}
	}

	for _, loc := range located {
		pg, errPg := e.getPage(loc.PID, t.heap, dbName, tableName)
		if errPg != nil {
			return 0, errPg
		}

		tuple := pg.GetTuple(loc.Slot)
		binary.LittleEndian.PutUint64(tuple[8:16], txID)

		e.bufPool.UnpinPageDirty(loc.PID, 0)
	}

	t.invalidatePosDirectory()
	t.rowCount.Add(-int64(len(located)))
	if len(e.getOrCreateIndexManager(dbName, tableName).All()) > 0 {
		if err := e.rebuildPositions(t); err != nil {
			return 0, err
		}
	}
	mutateLockReleased = true
	t.mu.Unlock()

	key := dbName + "/" + tableName
	t.lastTxID.Store(txID)

	e.mu.Lock()
	e.catalog.CurrentTxID = txID
	e.catalog.LastModified[key] = txID
	e.catalog.TxTimes = append(e.catalog.TxTimes, pageTxStamp{
		TxID:      txID,
		Timestamp: time.Now(),
	})
	if len(e.catalog.TxTimes) > maxTxTimesEntries {
		e.catalog.TxTimes = e.catalog.TxTimes[len(e.catalog.TxTimes)-keepTxTimesEntries:]
	}
	e.markCatalogDirty()
	e.mu.Unlock()

	return len(located), nil
}
