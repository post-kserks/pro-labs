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
	dir := t.TempDir()
	path := filepath.Join(dir, "db.wal")
	realFile, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	file := &CommitWALFile{File: realFile}
	journal, err := wal.OpenFile(path, file)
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
			t.Errorf("close storage: %v", err)
		}
	})
	if err := store.CreateDatabase("testdb"); err != nil {
		t.Fatal(err)
	}
	return store, manager, journal, file
}
