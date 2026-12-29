package executor

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"vaultdb/internal/core/index"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
)

func TestIndexNumericRangeMatchesScan(t *testing.T) {
	dir := t.TempDir()
	open := func() (*Session, *storage.PageStorageEngine) {
		t.Helper()
		txm := txmanager.NewManager()
		engine, err := storage.NewPageStorageEngine(dir, nil, txm)
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.RecoverFromWAL(); err != nil {
			_ = engine.Close()
			t.Fatal(err)
		}
		return NewSession(engine, nil, txm, nil), engine
	}
	session, engine := open()
	t.Cleanup(func() {
		session.Close()
		_ = engine.Close()
	})
	executeSQL(t, session, "CREATE DATABASE ranges")
	executeSQL(t, session, "USE ranges")
	executeSQL(t, session, "CREATE TABLE numbers (id INT, label TEXT)")
	executeSQL(t, session, "CREATE TABLE comparison (id INT, label TEXT)")

	values := make([]string, 215)
	for i := range values {
		values[i] = fmt.Sprintf("(%d,'initial')", i+1)
	}
	seed := strings.Join(values, ",")
	executeSQL(t, session, "INSERT INTO numbers VALUES "+seed)
	executeSQL(t, session, "INSERT INTO comparison VALUES "+seed)
	assertInitialRows := func() {
		t.Helper()
		for _, cutoff := range []int{20, 200} {
			query := fmt.Sprintf("SELECT id FROM numbers WHERE id < %d ORDER BY id", cutoff)
			result := executeSQL(t, session, query)
			want := make([][]string, cutoff-1)
			for i := range want {
				want[i] = []string{strconv.Itoa(i + 1)}
			}
			if !reflect.DeepEqual(result.Rows, want) {
				t.Errorf("%s returned %d rows, want %d in numerical order", query, len(result.Rows), len(want))
			}
		}
	}
	assertInitialRows()
	executeSQL(t, session, "CREATE INDEX numbers_id ON numbers(id)")
	assertInitialRows()
	boundaries := " VALUES (-9223372036854775808,'initial'),(-200,'initial'),(-20,'initial'),(-2,'initial'),(0,'initial'),(2,'initial'),(20,'initial'),(200,'initial'),(9223372036854775807,'initial'),(NULL,'initial')"
	executeSQL(t, session, "INSERT INTO numbers"+boundaries)
	executeSQL(t, session, "INSERT INTO comparison"+boundaries)

	predicates := []string{
		"id < 20", "id < 200", "id <= 20", "id > 2", "id >= 2",
		"id >= -20 AND id < 20", "id <= 200 AND id > 2", "id > 10 AND id <= 20",
		"id < -9223372036854775807", "id >= 9223372036854775807",
		"id < -200 AND id > 200", "id <= NULL", "id < 20.5", "id < '20'",
		"id < 'not a number'", "id < 20 AND label = 'initial'",
		"label = 'initial' AND id < 20",
	}
	compare := func() {
		t.Helper()
		for _, predicate := range predicates {
			query := "SELECT id, label FROM %s WHERE " + predicate + " ORDER BY id, label"
			read := func(table string) (*Result, error) {
				stmt, err := session.Parse(fmt.Sprintf(query, table))
				if err != nil {
					t.Fatal(err)
				}
				return session.Execute(stmt)
			}
			want, wantErr := read("comparison")
			got, gotErr := read("numbers")
			if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
				t.Errorf("%s returned error %v, scan returned %v", predicate, gotErr, wantErr)
				continue
			}
			if gotErr == nil && (!reflect.DeepEqual(got.Rows, want.Rows) || !reflect.DeepEqual(got.Columns, want.Columns)) {
				t.Errorf("%s returned %v, scan returned %v", predicate, got.Rows, want.Rows)
			}
		}
	}
	executeSQL(t, session, "CREATE INDEX numbers_label ON numbers(label)")
	labelIndex, ok := engine.GetIndex("ranges", "numbers", "numbers_label")
	if !ok {
		t.Fatal("index missing")
	}
	labelIndex.(*index.BTreeIndex).StoreColumns(0, map[string]interface{}{"id": int64(1), "label": "initial"})
	compare()

	mutate := func() {
		t.Helper()
		for _, table := range []string{"numbers", "comparison"} {
			executeSQL(t, session, "UPDATE "+table+" SET label='updated' WHERE label='initial' AND id >= 2 AND id < 20")
			executeSQL(t, session, "DELETE FROM "+table+" WHERE id >= 20 AND id < 200")
			executeSQL(t, session, "INSERT INTO "+table+" VALUES (10,'inserted')")
		}
	}
	mutate()
	compare()
	executeSQL(t, session, "BEGIN")
	for _, table := range []string{"numbers", "comparison"} {
		executeSQL(t, session, "UPDATE "+table+" SET label='pending' WHERE id <= 20")
		executeSQL(t, session, "DELETE FROM "+table+" WHERE id > 200")
	}
	compare()
	executeSQL(t, session, "ROLLBACK")
	compare()

	for range 2 {
		session.Close()
		if err := engine.Close(); err != nil {
			t.Fatal(err)
		}
		session, engine = open()
		executeSQL(t, session, "USE ranges")
		if _, ok := engine.GetIndex("ranges", "numbers", "numbers_id"); !ok {
			t.Fatal("numeric index missing after reopening")
		}
		compare()
	}
}
