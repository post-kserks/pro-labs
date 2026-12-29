package storage

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"vaultdb/internal/core/wal"
)

func TestRenameColumnPreservesAllIndexesAndHistoryAfterReopen(t *testing.T) {
	dir := t.TempDir()
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	open := func() *PageStorageEngine {
		t.Helper()
		journal, err := wal.Open(filepath.Join(dir, "rename.wal"))
		require(err)
		engine, err := NewPageStorageEngine(dir, journal, newTestTxManager())
		require(err)
		require(engine.RecoverFromWAL())
		return engine
	}

	const db, table = "shop", "products"
	engine := open()
	require(engine.CreateDatabase(db))
	require(engine.CreateTable(db, TableSchema{
		Name: table,
		Columns: []ColumnSchema{
			{Name: "id", Type: "INT", PrimaryKey: true},
			{Name: "region", Type: "TEXT"},
			{Name: "sku", Type: "TEXT"},
		},
		Constraints: []TableConstraint{{Name: "region_sku_unique", Type: "UNIQUE", Columns: []string{"region", "sku"}}},
	}))
	_, err := engine.InsertRows(db, table, []Row{{int64(1), "north", "first"}})
	require(err)
	before := engine.CurrentTxID()
	_, err = engine.UpdateRows(db, table, []int{0}, map[string]Value{"sku": "current"})
	require(err)
	history, err := engine.RowHistory(db, table, int64(1))
	require(err)
	if len(history) != 2 {
		t.Fatalf("fixture has %d row versions, want 2", len(history))
	}
	require(engine.CreateIndex(db, table, "by_sku", "sku", "HASH"))
	require(engine.CreateIndexUnique(db, table, "unique_sku", "sku", "BTREE"))
	require(engine.CreateIndexMultiUnique(db, table, "unique_location", []string{"region", "sku"}))
	require(engine.CreateIndexMulti(db, table, "by_sku_region", []string{"sku", "region"}))
	require(engine.CreateIndex(db, table, "by_region", "region", "HASH"))

	// Force preparation to fail before publication, leaving both live files usable.
	shadow := engine.tablePath(db, table) + ".rewrite.tmp"
	require(os.Mkdir(shadow, 0700))
	if err := engine.AlterTableRenameColumn(db, table, "sku", "code"); err == nil {
		t.Fatal("rename succeeded with an occupied staging directory")
	}
	cached := engine.schemas[db+"/"+table]
	if cached.Columns[2].Name != "sku" {
		t.Fatalf("failed rename published schema %+v", cached)
	}
	if idx, ok := engine.GetIndex(db, table, "unique_location"); !ok || idx.Column() != "region,sku" {
		t.Fatalf("failed rename changed composite index: %v", idx)
	}
	require(os.Remove(shadow))

	require(engine.AlterTableRenameColumn(db, table, "SKU", "code"))
	checkState := func(engine *PageStorageEngine) {
		t.Helper()
		schema := engine.schemas[db+"/"+table]
		if schema.Columns[2].Name != "code" || !reflect.DeepEqual(schema.Constraints[0].Columns, []string{"region", "code"}) {
			t.Fatalf("schema cache after rename: %+v", schema)
		}
		for _, want := range []struct {
			name, columns, key, kind string
			unique                   bool
		}{
			{"by_sku", "code", "current", "hash", false},
			{"unique_sku", "code", "current", "btree", true},
			{"unique_location", "region,code", "north\x00current", "composite", true},
			{"by_sku_region", "code,region", "current\x00north", "composite", false},
			{"by_region", "region", "north", "hash", false},
		} {
			idx, ok := engine.GetIndex(db, table, want.name)
			if !ok {
				t.Fatalf("missing %s", want.name)
			}
			if idx.Column() != want.columns || idx.IsUnique() != want.unique || idx.Type() != want.kind {
				t.Fatalf("%s metadata got columns=%q unique=%v type=%q", want.name, idx.Column(), idx.IsUnique(), idx.Type())
			}
			positions, ok := idx.Lookup(want.key)
			if !ok || len(positions) != 1 {
				t.Fatalf("%s lookup returned %v, found %v", want.name, positions, ok)
			}
		}

		versions, err := engine.RowHistory(db, table, int64(1))
		require(err)
		if !reflect.DeepEqual(versions, history) {
			t.Fatalf("row history changed: got %v, want %v", versions, history)
		}
		rows, err := engine.ReadRowsAsOf(db, table, before)
		require(err)
		if !reflect.DeepEqual(rows, []Row{{int64(1), "north", "first"}}) {
			t.Fatalf("historical read after rename: %v", rows)
		}
	}

	checkState(engine)
	require(engine.Close())
	engine = open()
	checkState(engine)
	require(engine.Close())
	engine = open()
	defer engine.Close()
	checkState(engine)
}
