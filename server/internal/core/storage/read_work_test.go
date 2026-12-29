package storage_test

import (
	"fmt"
	"testing"

	"vaultdb/internal/core/executor"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
)

func TestSessionReadWork(t *testing.T) {
	m := txmanager.NewManager()
	engine, err := storage.NewPageStorageEngine(t.TempDir(), nil, m)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := engine.CreateDatabase("work"); err != nil {
		t.Fatal(err)
	}
	reader := &storage.AuditReader{PageStorageEngine: engine}
	sql := func(store storage.StorageEngine) func(string) string {
		s := executor.NewSession(store, nil, m, nil)
		s.SetCurrentDatabase("work")
		t.Cleanup(s.Close)
		return func(q string) string {
			t.Helper()
			stmt, err := s.Parse(q)
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.Execute(stmt)
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			return fmt.Sprint(got.Rows)
		}
	}
	peer := sql(engine)
	query := sql(reader)
	peer("CREATE TABLE probe (id INT, v INT)")
	peer("INSERT INTO probe VALUES (1,10),(2,20),(3,30)")
	check := func(stage string, want storage.AuditReadWork) {
		t.Helper()
		got := reader.Work
		reader.Work = storage.AuditReadWork{}
		t.Logf("%s %+v", stage, got)
		if got != want {
			t.Fatalf("%s: work=%+v want=%+v", stage, got, want)
		}
	}
	const point = "SELECT v FROM probe WHERE id = 2"
	if query(point) != "[[20]]" || peer(point) != "[[20]]" {
		t.Fatal("scan")
	}
	check("scan", storage.AuditReadWork{Scans: 1, Slots: 3})
	if _, err := reader.ReadSampleRows("work", "probe", 2); err != nil {
		t.Fatal(err)
	}
	check("sample", storage.AuditReadWork{Samples: 1, Slots: 2})
	peer("CREATE INDEX probe_id ON probe(id)")
	if err := engine.AuditCheckpoint(); err != nil {
		t.Fatal(err)
	}
	engine.AuditCold()
	const miss = "SELECT v FROM probe WHERE id = 99"
	if query(miss) != "[]" {
		t.Fatal("cold miss")
	}
	check("cold miss", storage.AuditReadWork{})
	if query(point) != "[[20]]" {
		t.Fatal("warmup")
	}
	check("cold hit and directory", storage.AuditReadWork{PositionReads: 1, Slots: 4})
	if query(miss) != "[]" {
		t.Fatal("warm miss")
	}
	check("warm miss", storage.AuditReadWork{})
	if query(point) != "[[20]]" {
		t.Fatal("hit")
	}
	check("hit", storage.AuditReadWork{PositionReads: 1, Slots: 1})
	query("BEGIN")
	if query(point) != "[[20]]" {
		t.Fatal("snapshot")
	}
	query("ROLLBACK")
	check("snapshot", storage.AuditReadWork{Snapshots: 1, Slots: 3})
	peer("UPDATE probe SET v=42 WHERE id=2")
	if query("SELECT v FROM probe WHERE v=42") != "[[42]]" {
		t.Fatal("update")
	}
	check("versions", storage.AuditReadWork{Scans: 1, Slots: 4})
}
