package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
	"vaultdb/internal/core/wal"
)

type cteWALFile struct {
	*os.File
	writes, syncs, truncates atomic.Int64
}

func (f *cteWALFile) Write(p []byte) (int, error) { f.writes.Add(1); return f.File.Write(p) }
func (f *cteWALFile) Sync() error                 { f.syncs.Add(1); return f.File.Sync() }
func (f *cteWALFile) Truncate(n int64) error      { f.truncates.Add(1); return f.File.Truncate(n) }

type cteStore struct {
	storage.StorageEngine
	reads     int
	afterRead func(int)
}

func (s *cteStore) ReadCurrentRows(db, table string) ([]storage.Row, error) {
	rows, err := s.StorageEngine.ReadCurrentRows(db, table)
	if err == nil && table == "dim" {
		s.reads++
		if s.afterRead != nil {
			s.afterRead(s.reads)
		}
	}
	return rows, err
}

func openCTEDB(t *testing.T, dir string) (*Session, *cteStore, *cteWALFile) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, "cte.wal"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	probe := &cteWALFile{File: f}
	w, err := wal.OpenFile(f.Name(), probe)
	if err != nil {
		t.Fatal(err)
	}
	m := txmanager.NewManager()
	engine, err := storage.NewPageStorageEngine(dir, w, m)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := engine.RecoverFromWAL(); err != nil {
		t.Fatal(err)
	}
	store := &cteStore{StorageEngine: engine}
	s := NewSessionWithConfig(SessionConfig{Store: store, TxManager: m, WAL: w})
	t.Cleanup(s.Close)
	s.SetCurrentDatabase("perf")
	return s, store, probe
}

func seedCTEDim(t *testing.T, s *Session) {
	t.Helper()
	executeSQL(t, s, "CREATE DATABASE perf")
	executeSQL(t, s, "USE perf")
	executeSQL(t, s, "CREATE TABLE dim (id INT,v INT)")
	rows := make([]storage.Row, 100)
	for i := range rows {
		id := int64(i + 1)
		rows[i] = storage.Row{id, id * 37 % 100}
	}
	if n, err := s.Storage().InsertRows("perf", "dim", rows); err != nil || n != len(rows) {
		t.Fatalf("seed dim: %d %v", n, err)
	}
}

func TestCTEDirectDimNoWAL(t *testing.T) {
	s, store, f := openCTEDB(t, t.TempDir())
	seedCTEDim(t, s)
	direct := executeSQL(t, s, "SELECT id FROM dim")
	if len(direct.Rows) != 100 || direct.Schema == nil || direct.Schema.Columns[0].Type != "INT" {
		t.Fatal("invalid reference")
	}
	for i, row := range direct.Rows {
		if len(row) != 1 || row[0] != fmt.Sprint(i+1) {
			t.Fatalf("invalid reference row %d: %v", i, row)
		}
	}
	measure := func() [5]int64 {
		return [5]int64{f.writes.Load(), f.syncs.Load(), f.truncates.Load(), int64(store.SchemaVersion()), int64(store.CurrentTxID())}
	}
	before := measure()
	if before[0] == 0 || before[1] == 0 {
		t.Fatalf("missing seed I/O: %v", before)
	}
	for range 3 {
		local := executeSQL(t, s, "WITH q AS (SELECT id FROM dim) SELECT * FROM q")
		if local.Schema == nil || !reflect.DeepEqual(local.Schema.Columns, direct.Schema.Columns) || !reflect.DeepEqual(local.Rows, direct.Rows) || !reflect.DeepEqual(local.Columns, direct.Columns) {
			t.Fatalf("WITH differs from direct query: %+v", local)
		}
	}
	reads := store.reads
	got := executeSQL(t, s, "WITH q AS (SELECT id FROM dim) SELECT a.id FROM q a JOIN q b ON a.id=b.id ORDER BY a.id")
	if store.reads != reads+1 || !reflect.DeepEqual(got.Rows, direct.Rows) {
		t.Fatalf("reused CTE, reads %d: %v", store.reads-reads, got.Rows)
	}
	if after := measure(); after != before || store.TableExists("perf", "q") {
		t.Fatalf("WAL or catalog changed: %v -> %v", before, after)
	}
	t.Logf("Write/Sync/Truncate/schema/txID before %v after %v", before, measure())
}

const readWithCTE = "WITH q AS (SELECT id FROM dim) SELECT d.id FROM dim d JOIN q ON d.id=q.id"

func TestCTECancelDuringExecution(t *testing.T) {
	s, store, _ := openCTEDB(t, t.TempDir())
	seedCTEDim(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.SetServerContext(ctx)
	store.afterRead = func(n int) {
		if n == 1 {
			cancel()
		}
	}
	stmt, err := parser.Parse(readWithCTE)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Execute(stmt); !errors.Is(err, context.Canceled) || store.reads != 1 {
		t.Fatalf("cancellation at first read: reads %d, err %v", store.reads, err)
	}
	s.SetServerContext(context.Background())
	executeSQL(t, s, "CREATE TABLE q (id INT)")
}

func TestCTECrashDuringBody(t *testing.T) {
	const env = "VAULTDB_CTE_CRASH_DIR"
	if dir := os.Getenv(env); dir != "" {
		s, store, _ := openCTEDB(t, dir)
		seedCTEDim(t, s)
		executeSQL(t, s, "CREATE INDEX dim_id ON dim(id)")
		store.afterRead = func(n int) {
			// First read is the definition. The next is the body, while q is live.
			if n == 2 {
				os.Exit(73)
			}
		}
		executeSQL(t, s, readWithCTE)
		t.Fatal("missed CTE body barrier")
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCTECrashDuringBody$")
	cmd.Env = append(os.Environ(), env+"="+dir)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 73 {
		t.Fatalf("child: %v %s", err, out)
	}
	for i := 1; i <= 2; i++ {
		t.Run(fmt.Sprintf("open_%d", i), func(t *testing.T) {
			s, store, _ := openCTEDB(t, dir)
			tables, err := store.ListTables("perf")
			if err != nil || len(tables) != 2 || !store.TableExists("perf", "_objects") || !store.TableExists("perf", "dim") || store.TableExists("perf", "q") {
				t.Fatalf("catalog: %v %v", tables, err)
			}
			if got := executeSQL(t, s, "SELECT id,v FROM dim ORDER BY id").Rows; len(got) != 100 {
				t.Fatalf("source rows: %v", got)
			} else {
				for i, row := range got {
					if row[0] != fmt.Sprint(i+1) || row[1] != fmt.Sprint((i+1)*37%100) {
						t.Fatalf("row %d: %v", i, row)
					}
				}
			}
			if ids, ok := store.IndexLookup("perf", "dim", "id", "100"); !ok || fmt.Sprint(ids) != "[99]" {
				t.Fatalf("index: %v %v", ids, ok)
			}
			if got := executeSQL(t, s, readWithCTE).Rows; len(got) != 100 {
				t.Fatalf("WITH after reopen: %v", got)
			}
		})
	}
}
