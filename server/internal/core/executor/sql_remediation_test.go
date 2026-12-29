package executor

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
)

func remediationPeer(t *testing.T, s *Session) *Session {
	t.Helper()
	peer := NewSession(s.executor.storage, nil, s.TxManager, nil)
	peer.SetCurrentDatabase(s.CurrentDatabase())
	t.Cleanup(peer.Close)
	return peer
}

func remediationRows(t *testing.T, s *Session, query, want string) {
	t.Helper()
	if got := fmt.Sprint(executeSQL(t, s, query).Rows); got != want {
		t.Errorf("%s returned %s, want %s", query, got, want)
	}
}

func TestJoinOrderAfterAnalyze(t *testing.T) {
	a := setupSession(t)
	b := remediationPeer(t, a)
	executeSQL(t, a, "CREATE TABLE items (id INT)")
	executeSQL(t, a, "CREATE TABLE partners (pid INT, ref INT)")
	executeSQL(t, a, "CREATE TABLE orders (oid INT)")
	executeSQL(t, a, "INSERT INTO items VALUES (1),(2)")
	executeSQL(t, a, "INSERT INTO partners VALUES (1,7),(2,8)")
	executeSQL(t, a, "INSERT INTO orders VALUES (7)")
	const join = " FROM items i JOIN partners p ON i.id=p.pid "
	queries := []string{
		"SELECT i.id, p.ref, o.oid" + join + "JOIN orders o ON p.ref=o.oid ORDER BY i.id",
		"SELECT i.id, p.ref, o.oid" + join + "LEFT JOIN orders o ON p.ref=o.oid ORDER BY i.id",
	}
	expected := []*Result{executeSQL(t, a, queries[0]), executeSQL(t, a, queries[1])}
	if got := fmt.Sprint(expected[0].Rows); got != "[[1 7 7]]" {
		t.Fatal(got)
	}
	if got := expected[1].Rows; len(got) != 2 || got[1][0] != "2" || got[1][1] != "8" {
		t.Fatal(got)
	}
	executeSQL(t, a, "ANALYZE partners")
	executeSQL(t, a, "ANALYZE orders")

	for i, query := range queries {
		stmt, err := a.Parse(query)
		if err != nil {
			t.Fatal(err)
		}
		type answer struct {
			result *Result
			err    error
		}
		replies := make(chan answer, 2)
		for _, session := range []*Session{a, b} {
			go func() {
				got, err := session.Execute(stmt)
				replies <- answer{got, err}
			}()
		}
		for range 2 {
			select {
			case got := <-replies:
				if got.err != nil {
					t.Fatal(got.err)
				}
				if !reflect.DeepEqual(got.result.Rows, expected[i].Rows) || !reflect.DeepEqual(got.result.Columns, expected[i].Columns) {
					t.Errorf("JOIN result changed after ANALYZE: got %v %v, want %v %v", got.result.Columns, got.result.Rows, expected[i].Columns, expected[i].Rows)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("shared AST executions did not finish")
			}
		}
	}
	executeSQL(t, a, "CREATE TABLE empty_orders (oid INT)")
	executeSQLExpectError(t, a, "SELECT i.id FROM items i LEFT JOIN empty_orders o ON i.id=o.missing")
	executeSQLExpectError(t, a, "SELECT i.id FROM items i JOIN orders o ON missing.id=o.oid")
	executeSQLExpectError(t, a, "SELECT i.id FROM items i LEFT JOIN orders o ON i.id = o.oid / 0")
}

func TestSelectBypassesResultCache(t *testing.T) {
	a := setupSession(t)
	b := remediationPeer(t, a)
	b.resultCache = nil
	a.SetResultCacheConfig(32, 600)
	executeSQL(t, a, "CREATE TABLE items (id INT, qty INT, label TEXT)")
	executeSQL(t, a, "CREATE TABLE partners (pid INT, qty INT)")
	executeSQL(t, a, "INSERT INTO items VALUES (1,10,'Ab'),(2,20,'AB'),(3,10,'cd')")
	executeSQL(t, a, "INSERT INTO partners VALUES (1,30),(2,40)")
	for _, pair := range [][2]string{
		{"SELECT id AS x FROM items WHERE id=1", "SELECT qty AS x FROM items WHERE id=1"},
		{"SELECT UPPER(label) AS x FROM items WHERE id=1", "SELECT LOWER(label) AS x FROM items WHERE id=1"},
		{"SELECT i.qty AS x FROM items i JOIN partners p ON i.id=p.pid WHERE p.qty=30", "SELECT p.qty AS x FROM items i JOIN partners p ON i.id=p.pid WHERE p.qty=30"},
		{"SELECT COUNT(*) AS x FROM items GROUP BY qty ORDER BY x", "SELECT COUNT(*) AS x FROM items GROUP BY id ORDER BY x"},
		{"SELECT COUNT(*) AS x FROM items GROUP BY qty HAVING COUNT(*)=1", "SELECT COUNT(*) AS x FROM items GROUP BY qty HAVING COUNT(*)=2"},
	} {
		cold := [2]string{fmt.Sprint(executeSQL(t, b, pair[0]).Rows), fmt.Sprint(executeSQL(t, b, pair[1]).Rows)}
		if cold[0] == cold[1] {
			t.Fatalf("test needs distinct results: %v yielded %v", pair, cold)
		}
		for _, index := range []int{0, 1, 1, 0} {
			remediationRows(t, a, pair[index], cold[index])
		}
	}
	executeSQL(t, a, "PREPARE sample AS SELECT qty AS x FROM items WHERE id=$1")
	remediationRows(t, a, "EXECUTE sample(1)", "[[10]]")
	remediationRows(t, a, "EXECUTE sample(2)", "[[20]]")

	const query = "SELECT qty FROM items WHERE id=1"
	result := executeSQL(t, a, query)
	result.Rows[0][0] = "changed by caller"
	remediationRows(t, a, query, "[[10]]")
	if h, m, n := a.resultCache.Stats(); h != 0 || m != 0 || n != 0 {
		t.Fatalf("SELECT used the result cache: %d hits, %d misses, %d entries", h, m, n)
	}
}

func TestSelectFreshAcrossSessions(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			a := setupSession(t)
			b := remediationPeer(t, a)
			if enabled {
				a.SetResultCacheConfig(32, 600)
			} else {
				a.resultCache = nil
			}
			executeSQL(t, a, "CREATE TABLE items (id INT, qty INT)")
			executeSQL(t, a, "CREATE TABLE partners (pid INT, qty INT)")
			executeSQL(t, a, "INSERT INTO items VALUES (1,10)")
			executeSQL(t, a, "INSERT INTO partners VALUES (1,10)")
			const query = "SELECT qty FROM items WHERE id=1"
			const join = "SELECT p.qty FROM items i JOIN partners p ON i.id=p.pid"
			for _, tx := range []struct{ finish, want string }{{"ROLLBACK", "[[10]]"}, {"COMMIT", "[[20]]"}} {
				remediationRows(t, a, query, "[[10]]")
				remediationRows(t, a, join, "[[10]]")
				executeSQL(t, b, "BEGIN")
				executeSQL(t, b, "UPDATE items SET qty=20 WHERE id=1")
				executeSQL(t, b, "UPDATE partners SET qty=20 WHERE pid=1")
				executeSQL(t, b, tx.finish)
				remediationRows(t, a, query, tx.want)
				remediationRows(t, a, join, tx.want)
			}
		})
	}
}

func TestUniqueConcurrentInsert(t *testing.T) {
	for _, kind := range []struct{ name, column, second, wantError string }{
		{"UNIQUE", "TEXT UNIQUE", "'x'", "unique"},
		{"PRIMARY KEY", "TEXT PRIMARY KEY", "'x'", "primary key"},
		{"different keys", "TEXT UNIQUE", "'y'", ""},
	} {
		t.Run(kind.name, func(t *testing.T) {
			dir := t.TempDir()
			manager := txmanager.NewManager()
			store, err := storage.NewPageStorageEngine(dir, nil, manager)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if store != nil {
					_ = store.Close()
				}
			}()
			a := NewSession(store, nil, manager, nil)
			executeSQL(t, a, "CREATE DATABASE demo")
			a.SetCurrentDatabase("demo")
			b := remediationPeer(t, a)
			executeSQL(t, a, "CREATE TABLE uq (k "+kind.column+")")
			ready, start, done := make(chan struct{}, 2), make(chan struct{}), make(chan error, 2)
			for i, session := range []*Session{a, b} {
				value := []string{"'x'", kind.second}[i]
				stmt, err := parser.Parse("INSERT INTO uq VALUES (" + value + ")")
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					ready <- struct{}{}
					<-start
					_, err := session.Execute(stmt)
					done <- err
				}()
			}
			for range 2 {
				select {
				case <-ready:
				case <-time.After(5 * time.Second):
					t.Fatal("writers failed to reach barrier")
				}
			}
			close(start)
			success := 0
			for range 2 {
				select {
				case err := <-done:
					if err == nil {
						success++
					} else if kind.wantError == "" || !strings.Contains(err.Error(), kind.wantError) {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("concurrent insert did not finish")
				}
			}
			want := 1
			if kind.wantError == "" {
				want = 2
			}
			if success != want {
				t.Fatalf("%d successful writes, want %d", success, want)
			}
			a.Close()
			b.Close()
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store = nil
			reopened, err := storage.NewPageStorageEngine(dir, nil, txmanager.NewManager())
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err := reopened.RecoverFromWAL(); err != nil {
				t.Fatal(err)
			}
			if count, err := reopened.CountRows("demo", "uq"); err != nil || count != want {
				t.Fatalf("reopened row count=%d, error=%v, want %d", count, err, want)
			}
		})
	}
}

func TestUniqueMutationPaths(t *testing.T) {
	a := setupSession(t)
	b := remediationPeer(t, a)
	executeSQL(t, a, "CREATE TABLE uq (id INT PRIMARY KEY, k TEXT, part INT)")
	executeSQL(t, a, "CREATE UNIQUE INDEX uq_pair ON uq (k, part)")
	executeSQL(t, a, "INSERT INTO uq VALUES (1,'x',1),(2,'x',2),(3,NULL,2),(4,NULL,2)")
	for _, q := range []string{
		"INSERT INTO uq VALUES (5,'z',1),(6,'z',1)",
		"UPDATE uq SET part=1 WHERE id=2",
		"UPDATE uq SET id=1 WHERE id=2",
		"INSERT INTO uq VALUES (2,'y',1) ON CONFLICT (id) DO UPDATE SET part=1",
		"INSERT INTO uq SELECT 6,'x',1 FROM uq WHERE id=1",
	} {
		stmt, err := parser.Parse(q)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.Execute(stmt); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("%s returned %v, want duplicate error", q, err)
		}
	}
	path := filepath.Join(a.executor.storage.DataDir(), "batch.csv")
	if err := os.WriteFile(path, []byte("6,x,1\n7,z,1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	executeSQLExpectError(t, a, "COPY uq FROM 'batch.csv' WITH (FORMAT CSV)")
	remediationRows(t, a, "SELECT COUNT(*) FROM uq", "[[4]]")

	executeSQL(t, a, "BEGIN")
	executeSQL(t, a, "INSERT INTO uq VALUES (5,'z',1)")
	executeSQL(t, a, "ROLLBACK")
	executeSQL(t, b, "INSERT INTO uq VALUES (5,'z',1)")
	remediationRows(t, a, "SELECT COUNT(*) FROM uq", "[[5]]")

	executeSQL(t, a, "CREATE TABLE existing_dups (k INT)")
	executeSQL(t, a, "INSERT INTO existing_dups VALUES (1),(1)")
	executeSQLExpectError(t, a, "CREATE UNIQUE INDEX rejected ON existing_dups (k)")
	executeSQLExpectError(t, a, "ALTER TABLE existing_dups ADD CONSTRAINT rejected UNIQUE (k)")
	remediationRows(t, a, "SELECT COUNT(*) FROM existing_dups", "[[2]]")
	if _, ok := a.executor.storage.GetIndex("mydb", "existing_dups", "rejected"); ok {
		t.Fatal("invalid index was published")
	}
}

func TestUniqueCompositeIndexAfterReopen(t *testing.T) {
	dir := t.TempDir()
	open := func() (*storage.PageStorageEngine, *Session) {
		t.Helper()
		manager := txmanager.NewManager()
		engine, err := storage.NewPageStorageEngine(dir, nil, manager)
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.RecoverFromWAL(); err != nil {
			_ = engine.Close()
			t.Fatal(err)
		}
		session := NewSession(engine, nil, manager, nil)
		session.SetCurrentDatabase("demo")
		return engine, session
	}
	engine, a := open()
	executeSQL(t, a, "CREATE DATABASE demo")
	executeSQL(t, a, "CREATE TABLE uq (k TEXT, part INT)")
	executeSQL(t, a, "INSERT INTO uq VALUES ('x',1),('x',2)")
	executeSQL(t, a, "CREATE UNIQUE INDEX uq_pair ON uq (k, part)")
	a.Close()
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}

	engine, b := open()
	defer engine.Close()
	defer b.Close()
	idx, ok := engine.GetIndex("demo", "uq", "uq_pair")
	if !ok || !idx.IsUnique() || !reflect.DeepEqual(idx.Columns(), []string{"k", "part"}) {
		t.Fatalf("reopened composite constraint: %v", idx)
	}
	executeSQLExpectError(t, b, "INSERT INTO uq VALUES ('x',1)")
	executeSQL(t, b, "INSERT INTO uq VALUES ('x',3)")
	remediationRows(t, b, "SELECT COUNT(*) FROM uq", "[[3]]")
}
