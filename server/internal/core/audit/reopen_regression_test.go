package audit

import (
	"testing"
	"vaultdb/internal/core/storage"
)

func TestReviewAuditAppendAfterReopen(t *testing.T) {
	dir := t.TempDir()
	s, err := storage.NewPageStorageEngine(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	log := NewTableLog(s)
	if err = log.EnsureTable(); err != nil {
		t.Fatal(err)
	}
	if err = log.Append(Entry{Actor: "synthetic", Action: "test"}); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = storage.NewPageStorageEngine(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	log = NewTableLog(s)
	if err = log.EnsureTable(); err != nil {
		t.Fatal(err)
	}
	if err = log.Append(Entry{Actor: "synthetic", Action: "second"}); err != nil {
		t.Fatalf("audit cannot continue after reopen: %v", err)
	}
	ok, n, err := log.VerifyChain()
	if !ok || n != 2 || err != nil {
		t.Fatalf("audit continuity: %v %d %v", ok, n, err)
	}
}

func TestAuditMalformedRowNotIgnored(t *testing.T) {
	store := newMockStorage()
	l := NewTableLog(store)
	if err := l.EnsureTable(); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Entry{Actor: "user", Action: "first"}); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	table := store.databases[SystemDB][AuditTableName]
	table.rows = append(table.rows, storage.Row{int64(2), nil, "", "", "", "", "", "", "broken JSON"})
	store.mu.Unlock()
	if ok, _, err := l.VerifyChain(); ok || err == nil {
		t.Fatal("malformed row concealed by verifier")
	}
	reopened := NewTableLog(store)
	if err := reopened.EnsureTable(); err == nil {
		t.Fatal("corrupt log accepted on initialization")
	}
}

func TestAuditExplicitIDAndFailedAppend(t *testing.T) {
	store := newMockStorage()
	l := NewTableLog(store)
	if err := l.EnsureTable(); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Entry{ID: 5, Action: "explicit"}); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Entry{ID: 5, Action: "duplicate"}); err == nil {
		t.Fatal("duplicate ID accepted")
	}
	if err := l.Append(Entry{Action: "next"}); err != nil {
		t.Fatal(err)
	}
	entries, err := l.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[1].ID != 6 {
		t.Fatalf("unexpected entries %v", entries)
	}
	if ok, n, err := l.VerifyChain(); !ok || n != 2 || err != nil {
		t.Fatalf("invalid chain: %v %d %v", ok, n, err)
	}
}
