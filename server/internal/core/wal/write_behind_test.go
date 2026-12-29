package wal

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestWriteBehindBatching(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "wbb_batch.wal")
		w, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()

		wbb := NewWriteBehindBuffer(w, 10, 1*time.Second)
		defer wbb.Close()

		for i := 0; i < 10; i++ {
			payload, _ := json.Marshal(map[string]interface{}{"i": i})
			txID := w.nextTxID.Add(1)
			rec := &WALRecord{TxID: txID}
			rec.Data, _ = buildRecord(txID, OpInsert, payload, nil, nil)
			wbb.Append(rec)
		}

		// The batch threshold should wake the worker before the timer fires.
		synctest.Wait()

		entries, err := w.Recover()
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 10 {
			t.Fatalf("expected 10 entries, got %d", len(entries))
		}
	})
}

func TestWriteBehindFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wbb_flush.wal")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	wbb := NewWriteBehindBuffer(w, 100, 10*time.Second) // large batch and timeout
	defer wbb.Close()

	for i := 0; i < 5; i++ {
		payload, _ := json.Marshal(map[string]interface{}{"i": i})
		txID := w.nextTxID.Add(1)
		rec := &WALRecord{TxID: txID}
		rec.Data, _ = buildRecord(txID, OpInsert, payload, nil, nil)
		wbb.Append(rec)
	}

	// Explicit flush should write all pending records
	if err := wbb.Flush(); err != nil {
		t.Fatal(err)
	}

	entries, err := w.Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 5 {
		t.Fatalf("expected 5 entries, got %d", len(entries))
	}
}

type writeBehindSyncGate struct {
	File
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (f *writeBehindSyncGate) Sync() error {
	f.once.Do(func() {
		close(f.entered)
		<-f.release
	})
	return f.File.Sync()
}

func TestWriteBehindFlushWaitsForInFlightBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, err := Open(filepath.Join(t.TempDir(), "wbb_in_flight.wal"))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		gate := &writeBehindSyncGate{File: w.file, entered: make(chan struct{}), release: make(chan struct{})}
		w.file = gate
		wbb := NewWriteBehindBuffer(w, 1, time.Hour)
		defer wbb.Close()

		data, err := buildRecord(1, OpInsert, []byte(`{"i":1}`), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := wbb.Append(&WALRecord{TxID: 1, Data: data}); err != nil {
			t.Fatal(err)
		}
		<-gate.entered

		flushed := make(chan struct{})
		go func() {
			if err := wbb.Flush(); err != nil {
				t.Errorf("Flush: %v", err)
			}
			close(flushed)
		}()
		synctest.Wait()
		select {
		case <-flushed:
			t.Error("Flush returned while the background batch was still syncing")
		default:
		}
		close(gate.release)
		<-flushed
		if unsynced := w.UnsyncedRecords(); unsynced != 0 {
			t.Fatalf("Flush left %d records unsynced", unsynced)
		}
	})
}

func TestWriteBehindFailureRemainsObservable(t *testing.T) {
	for _, operation := range []string{"write", "sync"} {
		t.Run(operation, func(t *testing.T) {
			w, file, _ := openWithCountingFile(t)
			defer w.Close()
			if operation == "write" {
				file.failWriteAt = 0
			} else {
				file.syncErr = errors.New("injected sync failure")
			}
			w.EnableWriteBehind(100, time.Hour)
			worker := w.writeBehind
			if _, err := w.AppendWithWriteBehind(1, OpInsert, nil); err != nil {
				t.Fatal(err)
			}
			_, first := w.Flush()
			if first == nil || operation == "write" && !strings.Contains(first.Error(), "injected: disk full") ||
				operation == "sync" && !errors.Is(first, file.syncErr) {
				t.Fatalf("expected the injected %s error, got %v", operation, first)
			}
			if _, err := w.AppendWithWriteBehind(2, OpInsert, nil); !errors.Is(err, first) {
				t.Errorf("WAL append returned %v, want %v", err, first)
			}
			for _, check := range []struct {
				name string
				err  error
			}{
				{"buffer flush", worker.Flush()},
				{"buffer append", worker.Append(&WALRecord{})},
				{"disable", w.DisableWriteBehind()},
				{"buffer close", worker.Close()},
			} {
				if !errors.Is(check.err, first) {
					t.Errorf("%s returned %v, want the first error %v", check.name, check.err, first)
				}
			}
			if _, err := w.AppendWithWriteBehind(3, OpInsert, nil); !errors.Is(err, first) {
				t.Errorf("WAL append after disable returned %v, want %v", err, first)
			}
			if err := w.Close(); !errors.Is(err, first) {
				t.Errorf("WAL close returned %v, want %v", err, first)
			}
			if w.file != nil {
				t.Error("WAL close did not release its file after write-behind failure")
			}
		})
	}
}

func TestWriteBehindCloseDrainsPending(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wbb_close.wal")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	wbb := NewWriteBehindBuffer(w, 100, 10*time.Second) // large batch and timeout

	for i := 0; i < 5; i++ {
		payload, _ := json.Marshal(map[string]interface{}{"i": i})
		txID := w.nextTxID.Add(1)
		rec := &WALRecord{TxID: txID}
		rec.Data, _ = buildRecord(txID, OpInsert, payload, nil, nil)
		wbb.Append(rec)
	}

	// Close should flush pending records
	wbb.Close()

	entries, err := w.Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 5 {
		t.Fatalf("expected 5 entries, got %d", len(entries))
	}
}

func TestWriteBehindTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "wbb_timeout.wal")
		w, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()

		wbb := NewWriteBehindBuffer(w, 100, 50*time.Millisecond) // large batch, short timeout
		defer wbb.Close()

		// Append only 3 records — won't hit batch size
		for i := 0; i < 3; i++ {
			payload, _ := json.Marshal(map[string]interface{}{"i": i})
			txID := w.nextTxID.Add(1)
			rec := &WALRecord{TxID: txID}
			rec.Data, _ = buildRecord(txID, OpInsert, payload, nil, nil)
			wbb.Append(rec)
		}

		// Advance the fake clock to the timeout and let the worker finish.
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()

		entries, err := w.Recover()
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 3 {
			t.Fatalf("expected 3 entries, got %d", len(entries))
		}
	})
}

func TestWriteBehindConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wbb_concurrent.wal")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	wbb := NewWriteBehindBuffer(w, 50, 10*time.Millisecond)
	defer wbb.Close()

	var wg sync.WaitGroup
	const goroutines = 8
	const perGoroutine = 100

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				payload, _ := json.Marshal(map[string]interface{}{"g": g, "i": i})
				txID := w.nextTxID.Add(1)
				rec := &WALRecord{TxID: txID}
				rec.Data, _ = buildRecord(txID, OpInsert, payload, nil, nil)
				if err := wbb.Append(rec); err != nil {
					t.Errorf("append record from producer %d: %v", g, err)
					return
				}
			}
		}()
	}

	wg.Wait()

	if err := wbb.Flush(); err != nil {
		t.Fatal(err)
	}

	entries, err := w.Recover()
	if err != nil {
		t.Fatal(err)
	}
	expected := goroutines * perGoroutine
	if len(entries) != expected {
		t.Fatalf("expected %d entries, got %d", expected, len(entries))
	}
	var next [goroutines]int
	for _, entry := range entries {
		var payload struct{ G, I int }
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.G < 0 || payload.G >= goroutines || payload.I != next[payload.G] {
			t.Fatalf("out-of-order record from producer %d: %d (next per producer: %v)", payload.G, payload.I, next)
		}
		next[payload.G]++
	}
	for producer, count := range next {
		if count != perGoroutine {
			t.Errorf("producer %d: got %d records, want %d", producer, count, perGoroutine)
		}
	}
}

func TestWriteBehindEnableDisable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wbb_enable.wal")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	w.EnableWriteBehind(5, 50*time.Millisecond)
	defer w.DisableWriteBehind()

	txID, err := w.AppendWithWriteBehind(1, OpInsert, map[string]interface{}{"key": "val"})
	if err != nil {
		t.Fatal(err)
	}
	if txID != 1 {
		t.Errorf("txID = %d, want 1", txID)
	}

	if err := w.DisableWriteBehind(); err != nil {
		t.Fatal(err)
	}

	entries, err := w.Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
}

func TestWriteBehindFallbackWhenDisabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wbb_fallback.wal")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Without write-behind enabled, AppendWithWriteBehind falls back to AppendWithTx
	txID, err := w.AppendWithWriteBehind(1, OpInsert, map[string]interface{}{"v": 1})
	if err != nil {
		t.Fatal(err)
	}
	if txID != 1 {
		t.Errorf("txID = %d, want 1", txID)
	}

	entries, err := w.Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
}

func TestWriteBehindZeroMaxBufferDisabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wbb_zero.wal")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	w.EnableWriteBehind(0, 50*time.Millisecond)
	if w.writeBehind != nil {
		t.Fatal("expected writeBehind to be nil for maxBuffer=0")
	}
}

func TestWriteBehindPanicsOnDoubleEnable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wbb_panic.wal")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	w.EnableWriteBehind(5, 50*time.Millisecond)
	defer w.DisableWriteBehind()

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic on double EnableWriteBehind")
		}
	}()
	w.EnableWriteBehind(5, 50*time.Millisecond)
}

// ---------------------------------------------------------------------------
// Benchmarks: WriteBehindBuffer vs direct WAL writes
// ---------------------------------------------------------------------------

func BenchmarkWriteBehindAppend_100(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "wbb_bench.wal")

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w, _ := Open(path)
		wbb := NewWriteBehindBuffer(w, 64, 10*time.Millisecond)
		for j := 0; j < 100; j++ {
			payload, _ := json.Marshal(map[string]interface{}{"i": j})
			txID := w.nextTxID.Add(1)
			rec := &WALRecord{TxID: txID}
			rec.Data, _ = buildRecord(txID, OpInsert, payload, nil, nil)
			wbb.Append(rec)
		}
		wbb.Close()
		w.Close()
	}
}

func BenchmarkWriteBehindAppend_1K(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "wbb_bench_1k.wal")

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w, _ := Open(path)
		wbb := NewWriteBehindBuffer(w, 64, 10*time.Millisecond)
		for j := 0; j < 1000; j++ {
			payload, _ := json.Marshal(map[string]interface{}{"i": j})
			txID := w.nextTxID.Add(1)
			rec := &WALRecord{TxID: txID}
			rec.Data, _ = buildRecord(txID, OpInsert, payload, nil, nil)
			wbb.Append(rec)
		}
		wbb.Close()
		w.Close()
	}
}

func BenchmarkWriteBehindAppendWithWriteBehind_100(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "wbb_awb_bench.wal")

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w, _ := Open(path)
		w.EnableWriteBehind(64, 10*time.Millisecond)
		for j := 0; j < 100; j++ {
			w.AppendWithWriteBehind(uint64(j+1), OpInsert, map[string]interface{}{"i": j})
		}
		w.Close()
	}
}

func BenchmarkWriteBehindAppendWithWriteBehind_1K(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "wbb_awb_bench_1k.wal")

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w, _ := Open(path)
		w.EnableWriteBehind(64, 10*time.Millisecond)
		for j := 0; j < 1000; j++ {
			w.AppendWithWriteBehind(uint64(j+1), OpInsert, map[string]interface{}{"i": j})
		}
		w.Close()
	}
}
