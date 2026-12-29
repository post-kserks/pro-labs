package wal

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// WriteBehindBuffer batches WAL writes by buffering records in memory and
// flushing them to disk periodically or when the buffer reaches capacity.
// This amortizes fsync cost across multiple records for better throughput.
//
// Unlike GroupCommit which expects pre-built WALRecords from the caller,
// WriteBehindBuffer integrates directly with WAL.AppendWithWriteBehind for
// a simpler API: callers pass (xid, opType, payload) and the buffer
// handles serialization and batching.
type WriteBehindBuffer struct {
	wal           *WAL
	buffer        []*WALRecord
	mu            sync.Mutex
	maxBuffer     int
	flushInterval time.Duration
	flushCh       chan struct{}
	flushRequests chan chan struct{}
	done          chan struct{}
	stopped       chan struct{}
	err           error
}

// NewWriteBehindBuffer creates a write-behind buffer that batches WAL writes.
// maxBuffer is the maximum number of records before triggering a flush.
// flushInterval is the maximum time between flushes.
func NewWriteBehindBuffer(wal *WAL, maxBuffer int, flushInterval time.Duration) *WriteBehindBuffer {
	wbb := &WriteBehindBuffer{
		wal:           wal,
		buffer:        make([]*WALRecord, 0, maxBuffer),
		maxBuffer:     maxBuffer,
		flushInterval: flushInterval,
		flushCh:       make(chan struct{}, 1),
		flushRequests: make(chan chan struct{}),
		done:          make(chan struct{}),
		stopped:       make(chan struct{}),
	}
	go wbb.flushWorker()
	return wbb
}

// Append queues a pre-built WAL record for batched writing.
// The record will be written to disk and fsynced when the buffer is full
// or the flush interval fires, whichever comes first.
func (wbb *WriteBehindBuffer) Append(rec *WALRecord) error {
	wbb.mu.Lock()
	if err := wbb.err; err != nil {
		wbb.mu.Unlock()
		return err
	}
	select {
	case <-wbb.done:
		wbb.mu.Unlock()
		return errors.New("wal write-behind: buffer is closed")
	default:
	}
	wbb.buffer = append(wbb.buffer, rec)
	shouldFlush := len(wbb.buffer) >= wbb.maxBuffer
	wbb.mu.Unlock()

	if shouldFlush {
		select {
		case wbb.flushCh <- struct{}{}:
		default:
		}
	}
	return nil
}

func (wbb *WriteBehindBuffer) flushWorker() {
	defer close(wbb.stopped)
	ticker := time.NewTicker(wbb.flushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-wbb.flushCh:
			wbb.doFlush()
		case flushed := <-wbb.flushRequests:
			wbb.doFlush()
			close(flushed)
		case <-ticker.C:
			wbb.doFlush()
		case <-wbb.done:
			wbb.doFlush() // Final flush — ensure durability
			return
		}
	}
}

func (wbb *WriteBehindBuffer) doFlush() {
	wbb.mu.Lock()
	if wbb.err != nil || len(wbb.buffer) == 0 {
		wbb.mu.Unlock()
		return
	}
	batch := make([]*WALRecord, len(wbb.buffer))
	copy(batch, wbb.buffer)
	wbb.buffer = wbb.buffer[:0]
	wbb.mu.Unlock()

	// Write all records under WAL lock, then one fsync.
	wbb.wal.mu.Lock()
	defer wbb.wal.mu.Unlock()
	for _, rec := range batch {
		if err := wbb.wal.writeRecordRaw(*rec); err != nil {
			wbb.failLocked(fmt.Errorf("wal write-behind XID %d: %w", rec.TxID, err))
			return
		}
	}
	if err := wbb.wal.syncLocked(); err != nil {
		wbb.failLocked(fmt.Errorf("wal write-behind sync: %w", err))
	}
}

// failLocked is called by the worker with wal.mu held. Stop admitting writes
// once an acknowledged queue entry may be missing from the durable WAL.
func (wbb *WriteBehindBuffer) failLocked(err error) {
	wbb.mu.Lock()
	defer wbb.mu.Unlock()
	wbb.err = err
	wbb.buffer = nil
	if wbb.wal.writeErr == nil {
		wbb.wal.writeErr = err
	}
}

// Flush asks the worker to flush records appended before the call. Only the
// worker drains the queue, so this also waits for any in-flight batch.
func (wbb *WriteBehindBuffer) Flush() error {
	flushed := make(chan struct{})
	select {
	case wbb.flushRequests <- flushed:
		<-flushed
	case <-wbb.stopped:
	}
	return wbb.flushError()
}

// Close signals the flush worker to stop, performs a final flush, and waits
// for the worker goroutine to exit.
func (wbb *WriteBehindBuffer) Close() error {
	wbb.mu.Lock()
	select {
	case <-wbb.done:
	default:
		close(wbb.done)
	}
	wbb.mu.Unlock()
	<-wbb.stopped
	return wbb.flushError()
}

func (wbb *WriteBehindBuffer) flushError() error {
	wbb.mu.Lock()
	defer wbb.mu.Unlock()
	return wbb.err
}
