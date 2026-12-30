package storage

// These controls exist only in the storage test binary. Never discard dirty pages.
func (e *PageStorageEngine) AuditCheckpoint() error      { return e.doCheckpoint() }
func (e *PageStorageEngine) AuditStats() BufferPoolStats { return e.bufPool.Stats() }
func (e *PageStorageEngine) AuditCold() {
	if e.bufPool.Stats().DirtyCount != 0 {
		panic("dirty buffer at audit boundary")
	}
	for _, t := range e.tables {
		e.bufPool.invalidateHeap(t.tableID, t.heapKey, false)
		t.invalidatePosDirectory()
	}
	if e.bufPool.Stats().Used != 0 {
		panic("pinned audit page")
	}
}

// AuditReader belongs to a single diagnostic session. Other sessions and
// maintenance workers use the original engine and cannot affect these totals.
// Use one reader per worker, and snapshot/reset only between statements.
type AuditReader struct {
	*PageStorageEngine
	Work AuditReadWork
}

type AuditReadWork struct {
	Scans, Snapshots, Samples, PositionReads, Slots uint64
}

func (r *AuditReader) ReadCurrentRows(db, table string) ([]Row, error) {
	r.Work.Scans++
	return r.read(db, table, 0)
}

func (r *AuditReader) ReadRowsAsOf(db, table string, xid uint64) ([]Row, error) {
	r.Work.Snapshots++
	return r.read(db, table, xid)
}

func (r *AuditReader) read(db, table string, xid uint64) ([]Row, error) {
	var v readVisits
	rows, err := r.readRowsObserved(db, table, xid, nil, 0, LockModeNone, &v)
	r.Work.Slots += v.slots
	return rows, err
}

func (r *AuditReader) ReadRowsByPositions(db, table string, positions []int) ([]Row, error) {
	var v readVisits
	r.Work.PositionReads++
	rows, err := r.readPositionsObserved(db, table, positions, &v)
	r.Work.Slots += v.slots
	return rows, err
}

func (r *AuditReader) ReadSampleRows(db, table string, limit int) ([]Row, error) {
	var v readVisits
	r.Work.Samples++
	rows, err := r.readSampleObserved(db, table, limit, &v)
	r.Work.Slots += v.slots
	return rows, err
}

// AuditDropPositions is called between statements on the isolated test engine.
func (e *PageStorageEngine) AuditDropPositions() {
	for _, t := range e.tables {
		t.invalidatePosDirectory()
	}
}
