package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"vaultdb/internal/core/storage/page"
	"vaultdb/internal/core/wal"
)

// A writeBatch exists only while the caller owns the publication lock, the
// checkpoint read barrier and writeMu. No transaction state is shared by
// concurrent callers. All nested DML receives this same engine view.
type writeBatch struct {
	*PageStorageEngine
	xid     uint64
	touched map[string]*pageTable
	after   []func()
	failure error
}

func (e *PageStorageEngine) PageEngine() *PageStorageEngine { return e }
func (e *PageStorageEngine) Journal() *wal.WAL              { return e.wal }

func (e *PageStorageEngine) SnapshotXID() uint64 {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	return e.txCounter.Load()
}
func (b *writeBatch) SnapshotXID() uint64 { return b.xid }

// AfterCommit defers version bumps and notifications until the write decision.
func AfterCommit(s StorageEngine, fn func()) {
	if b, ok := s.(*writeBatch); ok {
		b.after = append(b.after, fn)
		return
	}
	fn()
}

// FailWrite propagates nested failures from hooks without an error return.
func FailWrite(s StorageEngine, err error) {
	if b, ok := s.(*writeBatch); ok && b.failure == nil {
		b.failure = err
	}
}

func CheckHealthy(s StorageEngine) error {
	if s != nil {
		if e := s.PageEngine(); e != nil && e.wal != nil {
			return e.wal.Err()
		}
	}
	return nil
}

// AtomicWrite assigns the durable XID in publication order. The logical
// session ID is only used for stand-alone session journals (no engine WAL).
// The engine journal always owns the decision when configured.
func AtomicWrite(s StorageEngine, logicalID uint64, async bool, journal *wal.WAL, apply func(StorageEngine) error) error {
	if _, nested := s.(*writeBatch); nested {
		return apply(s)
	}
	e := s.PageEngine()
	if e == nil {
		return apply(s)
	}
	e.checkpointMu.RLock()
	defer e.checkpointMu.RUnlock()
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	if err := CheckHealthy(e); err != nil {
		return err
	}
	if e.wal != nil {
		journal = e.wal
	}
	b := &writeBatch{PageStorageEngine: e, xid: e.nextTxID(), touched: make(map[string]*pageTable)}
	decisionID := b.xid
	if e.wal == nil && logicalID != 0 {
		decisionID = logicalID
	}
	decided := false
	defer func() {
		// Unwind also on panic before returning control to a server handler.
		if !decided {
			if err := b.rollback(); err != nil {
				if journal != nil {
					journal.Poison(err)
				}
				panic(err)
			}
		}
	}()
	err := apply(b)
	if err == nil {
		err = b.failure
	}
	if err == nil && journal != nil && (logicalID != 0 || len(b.touched) != 0) {
		// A Sync failure after writing the decision cannot be compensated.
		// A failed append that did not leave a record can still be rolled back.
		decided = true
		// Both synchronous and asynchronous decisions need the wall-clock
		// timestamp for PITR. Compute it inside the publication/write barrier.
		commit := wal.CommitPayload{Timestamp: time.Now().UnixNano()}
		if async {
			// Append in order. The next batch sync, synchronous commit, eviction,
			// checkpoint or close makes this prefix durable. No deferred append queue.
			_, err = journal.AppendWithTx(decisionID, wal.OpCommit, commit)
		} else {
			_, err = journal.AppendCommitSync(decisionID, commit)
		}
		if err != nil && (errors.Is(err, wal.ErrCommitUnknown) || journal.Err() != nil) {
			return err
		}
	}
	decided = true
	if err != nil {
		if undoErr := b.rollback(); undoErr != nil {
			if journal != nil {
				journal.Poison(undoErr)
			}
			return errors.Join(err, undoErr)
		}
		if journal != nil && len(b.touched) > 0 {
			if _, abortErr := journal.AppendWithTx(decisionID, wal.OpAbort, nil); abortErr != nil {
				return errors.Join(err, abortErr)
			}
		}
		return err
	}
	for _, fn := range b.after {
		fn()
	}
	return nil
}

// A failed batch may have evicted dirty pages. Undo by physical XID (including
// the failing operation), never by matching values or by running inverse SQL.
// Keep inserted slots as tombstones so WAL replay cannot alias a newer slot.
func (b *writeBatch) rollback() error {
	for key, t := range b.touched {
		t.mu.Lock()
		err := b.undoTable(t)
		t.mu.Unlock()
		if err != nil {
			return fmt.Errorf("rollback %s, reopen database for recovery: %w", key, err)
		}
		b.mu.Lock()
		b.catalog.RowCounts[key] = int(t.rowCount.Load())
		b.markCatalogDirty()
		b.mu.Unlock()
	}
	return nil
}

func (b *writeBatch) undoTable(t *pageTable) error {
	total, err := t.heap.PageCount()
	if err != nil {
		return err
	}
	for g := uint32(0); g < total; g++ {
		pid := t.pageIDAt(g)
		pg, err := b.getPage(pid, t.heap, t.schema.Database, t.schema.Name)
		if err != nil {
			return err
		}
		dirty := false
		for slot := uint16(0); slot < pg.Header().NItems; slot++ {
			tuple := pg.GetTuple(slot)
			if len(tuple) < 16 {
				continue
			}
			if binary.LittleEndian.Uint64(tuple)&TxIDMask == b.xid {
				binary.LittleEndian.PutUint64(tuple[8:], b.xid)
				dirty = true
			} else if binary.LittleEndian.Uint64(tuple[8:])&TxIDMask == b.xid {
				binary.LittleEndian.PutUint64(tuple[8:], 0)
				binary.LittleEndian.PutUint64(tuple, binary.LittleEndian.Uint64(tuple)&(TxIDMask|hotHeapTupleFlag))
				dirty = true
			}
		}
		b.unpinPage(pid, dirty)
	}
	return b.rebuildPositions(t)
}

// UPDATE appends versions and DELETE shifts subsequent row positions. Rebuild
// positional indexes from the same live tuple order used by sequential scans.
func (e *PageStorageEngine) rebuildPositions(t *pageTable) error {
	t.invalidatePosDirectory()
	indexes := e.getOrCreateIndexManager(t.schema.Database, t.schema.Name).All()
	var rows []Row
	complete := true
	boundary := e.txCounter.Load()
	if err := e.scanTuples(t, func(_ page.PageID, _ *page.Page, _ uint16, created, deleted uint64, row Row) (bool, error) {
		if e.visibleAt(created, deleted, boundary) != (deleted == 0) {
			complete = false
		}
		if deleted == 0 {
			rows = append(rows, row)
		}
		return false, nil
	}); err != nil {
		return err
	}
	t.rowCount.Store(int64(len(rows)))
	if len(indexes) != 0 {
		indexable := e.rowsToIndexable(rows)
		for _, idx := range indexes {
			rebuildIndex(idx, t.schema, indexable, complete)
		}
	}
	return nil
}

func (b *writeBatch) touch(db, table string) error {
	t, err := b.getOrCreateTable(db, table)
	if err == nil {
		b.touched[db+"/"+table] = t
	}
	return err
}

func (e *PageStorageEngine) autoWrite(apply func(StorageEngine) (int, error)) (int, error) {
	var count int
	err := AtomicWrite(e, 0, false, nil, func(s StorageEngine) error {
		var err error
		count, err = apply(s)
		return err
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// A nested command must not upgrade the checkpoint read lock or perform
// non-rollbackable catalog changes as part of a row batch.
func (b *writeBatch) CreateTable(string, TableSchema) error {
	return errors.New("cannot create table inside a row write")
}

func (b *writeBatch) DropTable(string, string) error {
	return errors.New("cannot drop table inside a row write")
}

func (b *writeBatch) DropDatabase(string) error {
	return errors.New("cannot drop database inside a row write")
}
