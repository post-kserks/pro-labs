package testutil

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
	"vaultdb/internal/core/wal"
)

// CommitWALFile can pause one real WAL Sync after the test has finished setup.
type CommitWALFile struct {
	*os.File
	nextSync atomic.Pointer[blockedSync]
}

type blockedSync struct {
	entered chan struct{}
	release chan struct{}
	err     error
}

const commitTestWALName = "db.wal"

func (f *CommitWALFile) Sync() error {
	if pending := f.nextSync.Swap(nil); pending != nil {
		close(pending.entered)
		<-pending.release
		if pending.err != nil {
			return pending.err
		}
	}
	return f.File.Sync()
}

// BlockNextSync returns a notification for when Sync starts and a release
// function. Defer release before waiting for a protocol response.
func (f *CommitWALFile) BlockNextSync(err error) (<-chan struct{}, func()) {
	pending := &blockedSync{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		err:     err,
	}
	f.nextSync.Store(pending)
	return pending.entered, sync.OnceFunc(func() { close(pending.release) })
}

func OpenCommitTestDatabase(t *testing.T) (*storage.PageStorageEngine, *txmanager.Manager, *wal.WAL, *CommitWALFile) {
	t.Helper()
	store, manager, journal, file, _ := OpenCommitTestDatabaseAt(t, t.TempDir())
	return store, manager, journal, file
}

// OpenCommitTestDatabaseAt returns a close function for tests that reopen dir.
// Cleanup also closes the store if the test fails before it can reopen.
func OpenCommitTestDatabaseAt(t *testing.T, dir string) (*storage.PageStorageEngine, *txmanager.Manager, *wal.WAL, *CommitWALFile, func() error) {
	t.Helper()
	path := filepath.Join(dir, commitTestWALName)
	realFile, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	file := &CommitWALFile{File: realFile}
	journal, err := wal.OpenFile(path, file)
	if err != nil {
		_ = realFile.Close()
		t.Fatal(err)
	}
	manager := txmanager.NewManager()
	store, err := storage.NewPageStorageEngine(dir, journal, manager)
	if err != nil {
		_ = journal.Close()
		t.Fatal(err)
	}
	closeStore := sync.OnceValue(store.Close)
	t.Cleanup(func() {
		if err := closeStore(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	})
	if err := store.CreateDatabase("testdb"); err != nil {
		t.Fatal(err)
	}
	return store, manager, journal, file, closeStore
}

func ReopenCommitTestDatabase(t *testing.T, dir string) (*storage.PageStorageEngine, *txmanager.Manager, *wal.WAL) {
	t.Helper()
	journal, err := wal.Open(filepath.Join(dir, commitTestWALName))
	if err != nil {
		t.Fatal(err)
	}
	manager := txmanager.NewManager()
	store, err := storage.NewPageStorageEngine(dir, journal, manager)
	if err != nil {
		_ = journal.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close recovered storage: %v", err)
		}
	})
	if err := store.RecoverFromWAL(); err != nil {
		t.Fatal(err)
	}
	return store, manager, journal
}

func RequireCommitWALRecords(t *testing.T, journal *wal.WAL, baseline int, committed bool) {
	t.Helper()
	records, err := journal.Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) < baseline {
		t.Fatalf("journal lost setup records: have %d, want at least %d", len(records), baseline)
	}
	var writes []wal.Entry
	for _, entry := range records[baseline:] {
		switch entry.OpType {
		case wal.OpPageInsert, wal.OpCommit, wal.OpAbort:
			writes = append(writes, entry)
		}
	}
	if !committed {
		if len(writes) != 0 {
			t.Fatalf("interrupted transaction wrote data or a decision: %+v", writes)
		}
		return
	}
	if len(writes) != 2 || writes[0].OpType != wal.OpPageInsert ||
		writes[1].OpType != wal.OpCommit || writes[0].TxID != writes[1].TxID {
		t.Fatalf("want exactly one insert and one commit for the same transaction, got %+v", writes)
	}
}
