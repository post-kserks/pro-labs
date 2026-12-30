package storage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/scalar"
	"vaultdb/internal/core/wal"
)

func TestRecoveryRetainsWALOnInvalidConstraintDefinitions(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		corrupt      func(*TableSchema)
	}{
		{"check_existing_row", "violated", func(schema *TableSchema) {
			schema.Constraints[1].Expr = "qty >= 12"
		}},
		{"check_wal_row", "violated", func(schema *TableSchema) {
			schema.Constraints[1].Expr = "qty BETWEEN 10 AND 25"
		}},
		{"fk_existing_row", "violated", func(schema *TableSchema) {
			schema.Constraints[0].RefTable = "other_parent"
		}},
		{"check_unknown_column", "missing_qty", func(schema *TableSchema) {
			schema.Constraints[1].Expr = "ABS(missing_qty) > 0"
		}},
		{"check_nonpredicate", "predicate", func(schema *TableSchema) {
			schema.Constraints[1].Expr = "qty + 1"
		}},
		{"check_trailing_tokens", "after expression", func(schema *TableSchema) {
			schema.Constraints[1].Expr = "qty > 0 qty"
		}},
		{"fk_unknown_column", "missing_id", func(schema *TableSchema) {
			schema.Constraints[0].Columns = []string{"missing_id"}
		}},
		{"fk_unknown_parent", "missing_parent", func(schema *TableSchema) {
			schema.Constraints[0].RefTable = "missing_parent"
		}},
		{"fk_unknown_parent_column", "missing_parent_id", func(schema *TableSchema) {
			schema.Constraints[0].RefCols = []string{"missing_parent_id"}
		}},
		{"fk_incompatible_type", "incompatible column types", func(schema *TableSchema) {
			schema.Constraints[0].RefCols = []string{"label"}
		}},
		{"fk_incompatible_arity", "incompatible column lists", func(schema *TableSchema) {
			schema.Constraints[0].RefCols = []string{"id", "label"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			live, history := seedHeapSwap(t, dir, "add_constraint")
			e := checkpointDB(t, dir)
			// Discovery opens the parent after the child (items, then parent).
			assertHeapSwapOK(t, e.CreateTable(heapSwapDB, TableSchema{Name: "parent", Columns: []ColumnSchema{
				{Name: "id", Type: "INT", PrimaryKey: true},
				{Name: "qty", Type: "INT"},
				{Name: "label", Type: "TEXT"},
			}}))
			_, err := e.InsertRows(heapSwapDB, "parent", []Row{{int64(1), int64(10), "one"}, {int64(2), int64(20), "two"}, {int64(3), int64(30), "three"}})
			assertHeapSwapOK(t, err)
			if tc.name == "fk_existing_row" {
				assertHeapSwapOK(t, e.CreateTable(heapSwapDB, TableSchema{Name: "other_parent", Columns: []ColumnSchema{
					{Name: "id", Type: "INT", PrimaryKey: true},
				}}))
				_, err = e.InsertRows(heapSwapDB, "other_parent", []Row{{int64(2)}, {int64(3)}})
				assertHeapSwapOK(t, err)
			}
			fk := TableConstraint{
				Name: "items_parent", Type: "FOREIGN_KEY", Columns: []string{"ID"},
				RefTable: "parent", RefCols: []string{"ID"},
			}
			assertHeapSwapOK(t, e.AlterTableAddConstraint(heapSwapDB, heapSwapTable, fk,
				func(_ *TableSchema, rows []Row, ref *TableSchema, parents []Row) error {
					if len(rows) != 2 || ref.Name != "parent" || len(parents) != 3 {
						return fmt.Errorf("unexpected FK fixture: rows=%v parents=%v", rows, parents)
					}
					return nil
				}))
			assertHeapSwapOK(t, e.Close())

			crashDuringHeapSwap(t, dir, "add_constraint", heapBeforeOldRemoval)
			journal, err := wal.Open(filepath.Join(dir, "checkpoint.wal"))
			assertHeapSwapOK(t, err)
			// Only the WAL contains this committed row.
			logRecoveryRow(t, journal, heapSwapDB, heapSwapTable, 100, 3, 3, true)
			assertHeapSwapOK(t, journal.Close())

			path := filepath.Join(live, "_schema.json")
			data, err := os.ReadFile(path)
			assertHeapSwapOK(t, err)
			var original TableSchema
			assertHeapSwapOK(t, json.Unmarshal(data, &original))
			if len(original.Constraints) != 2 || original.Constraints[0].Name != fk.Name || !reflect.DeepEqual(original.Constraints[1], positiveQuantityConstraint()) {
				t.Fatalf("unexpected fixture constraints: %+v", original.Constraints)
			}
			// A persisted legacy expression can use a function as an operand.
			original.Constraints[1].Expr = "ABS(qty) > 0"
			repaired, err := json.Marshal(original)
			assertHeapSwapOK(t, err)
			var broken TableSchema
			assertHeapSwapOK(t, json.Unmarshal(repaired, &broken))
			tc.corrupt(&broken)
			data, err = json.Marshal(broken)
			assertHeapSwapOK(t, err)
			assertHeapSwapOK(t, writeDurableFile(path, data))
			previous := live + previousHeap
			previousSchemaPath := filepath.Join(previous, "_schema.json")
			previousSchema, err := os.ReadFile(previousSchemaPath)
			assertHeapSwapOK(t, err)
			walBefore := readPendingWAL(t, dir)

			e = openBeforeReplay(t, dir)
			err = e.RecoverFromWAL()
			assertHeapSwapOK(t, e.Close())
			if err == nil || !strings.Contains(err.Error(), "demo/items") || !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("want recovery error for demo/items containing %q, got %v", tc.reason, err)
			}
			walAfter, err := os.ReadFile(filepath.Join(dir, "checkpoint.wal"))
			assertHeapSwapOK(t, err)
			if !bytes.Equal(walBefore, walAfter) {
				t.Error("recovery modified WAL after seeing an invalid constraint definition")
			}
			previousAfter, err := os.ReadFile(previousSchemaPath)
			if err != nil || !bytes.Equal(previousSchema, previousAfter) {
				t.Errorf("recovery modified previous schema after seeing an invalid constraint definition: %v", err)
			}
			if t.Failed() {
				return
			}

			assertHeapSwapOK(t, writeDurableFile(path, repaired))
			for range 2 {
				e = checkpointDB(t, dir)
				schema, err := e.GetTableSchema(heapSwapDB, heapSwapTable)
				assertHeapSwapOK(t, err)
				if !reflect.DeepEqual(schema.Constraints, original.Constraints) {
					t.Fatalf("reopened with unexpected constraints: %+v", schema.Constraints)
				}
				rows, err := e.ReadCurrentRows(heapSwapDB, heapSwapTable)
				assertHeapSwapOK(t, err)
				if want := []Row{{int64(1), int64(11)}, {int64(2), int64(20)}, {int64(3), int64(30)}}; !reflect.DeepEqual(rows, want) {
					t.Fatalf("recovered rows: %v, want %v", rows, want)
				}
				versions, err := e.RowHistory(heapSwapDB, heapSwapTable, int64(1))
				assertHeapSwapOK(t, err)
				if !reflect.DeepEqual(versions, history) {
					t.Fatalf("row history changed: %v, want %v", versions, history)
				}
				positions, ok := e.IndexLookup(heapSwapDB, heapSwapTable, "qty", "30")
				if !ok || !reflect.DeepEqual(positions, []int{2}) {
					t.Fatalf("recovered index positions: %v, found %t", positions, ok)
				}
				assertHeapSwapOK(t, e.Close())
				checkHeapSwapPath(t, previous, false)
			}
		})
	}
}

func TestRecoveryValidatesConstraintDefinitionsAfterSchemaReplay(t *testing.T) {
	dir := t.TempDir()
	e := checkpointDB(t, dir)
	seedCheckpoint(t, e)
	assertHeapSwapOK(t, e.doCheckpoint())
	schema, err := e.GetTableSchema("demo", "items")
	assertHeapSwapOK(t, err)
	want := positiveQuantityConstraint()
	schema.Constraints = []TableConstraint{want}
	repaired, err := json.Marshal(schema)
	assertHeapSwapOK(t, err)

	// A durable schema record must be able to replace invalid on-disk
	// metadata before recovery checks the final constraint definitions.
	_, err = e.wal.Append(wal.OpSchemaWrite, wal.WALSchemaWritePayload{DB: "demo", Table: "items", Schema: string(repaired)})
	assertHeapSwapOK(t, err)
	assertHeapSwapOK(t, e.Close())
	schema.Constraints[0].Expr = "unknown_qty > 0"
	broken, err := json.Marshal(schema)
	assertHeapSwapOK(t, err)
	assertHeapSwapOK(t, writeDurableFile(e.schemaPathFor("demo", "items"), broken))

	for range 2 {
		e = checkpointDB(t, dir)
		schema, err := e.GetTableSchema("demo", "items")
		assertHeapSwapOK(t, err)
		if !reflect.DeepEqual(schema.Constraints, []TableConstraint{want}) {
			t.Fatalf("replayed constraints: %+v", schema.Constraints)
		}
		assertHeapSwapOK(t, e.Close())
	}
}

func TestRecoveryCheckFinalVisibleRows(t *testing.T) {
	for _, withWAL := range []bool{false, true} {
		t.Run(fmt.Sprintf("wal=%t", withWAL), func(t *testing.T) {
			dir := t.TempDir()
			live, history := seedHeapSwap(t, dir, "add_constraint")
			crashDuringHeapSwap(t, dir, "add_constraint", heapBeforeOldRemoval)
			path := filepath.Join(live, "_schema.json")
			data, err := os.ReadFile(path)
			assertHeapSwapOK(t, err)
			var schema TableSchema
			assertHeapSwapOK(t, json.Unmarshal(data, &schema))
			if withWAL {
				journal, err := wal.Open(filepath.Join(dir, "checkpoint.wal"))
				assertHeapSwapOK(t, err)
				// An in-progress insert would violate the final predicate before undo.
				logRecoveryRow(t, journal, heapSwapDB, heapSwapTable, 100, 3, 3, false)
				logRecoveryRow(t, journal, heapSwapDB, heapSwapTable, 101, 4, 4, true)
				assertHeapSwapOK(t, journal.Close())
			}
			previous := live + previousHeap
			readJournal := func() []byte {
				data, err := os.ReadFile(filepath.Join(dir, "checkpoint.wal"))
				assertHeapSwapOK(t, err)
				return data
			}
			before := readJournal()
			if (len(before) > 0) != withWAL {
				t.Fatalf("unexpected WAL size %d, withWAL=%t", len(before), withWAL)
			}
			open := func() *PageStorageEngine {
				if withWAL {
					return openBeforeReplay(t, dir)
				}
				e, err := NewPageStorageEngine(dir, nil, newTestTxManager())
				assertHeapSwapOK(t, err)
				return e
			}
			replace := func(expr string) {
				schema.Constraints[0].Expr = expr
				data, err := json.Marshal(schema)
				assertHeapSwapOK(t, err)
				assertHeapSwapOK(t, writeDurableFile(path, data))
			}
			for _, bad := range []string{"qty > 11", "unregistered_fn(qty) > 0"} {
				replace(bad)
				e := open()
				err = e.RecoverFromWAL()
				assertHeapSwapOK(t, e.Close())
				if err == nil || !strings.Contains(err.Error(), "demo/items") {
					t.Fatalf("expected refusal for %q, got %v", bad, err)
				}
				if !bytes.Equal(before, readJournal()) {
					t.Fatal("journal changed after failed validation")
				}
				checkHeapSwapPath(t, previous, true)
			}
			// Ignore the replaced qty=10 and aborted qty=30. Exercise predicates
			// from legacy metadata even though current ADD CHECK is more restrictive.
			replace("qty IN (11,20,40) AND NOT (qty BETWEEN 21 AND 39) AND (qty + 2) > 12 AND LENGTH(CAST(qty AS TEXT)) = 2")
			for range 2 {
				e := open()
				assertHeapSwapOK(t, e.RecoverFromWAL())
				rows, err := e.ReadCurrentRows(heapSwapDB, heapSwapTable)
				assertHeapSwapOK(t, err)
				want := "[[1 11] [2 20]]"
				if withWAL {
					want = "[[1 11] [2 20] [4 40]]"
				}
				if fmt.Sprint(rows) != want {
					t.Fatalf("rows %v, want %s", rows, want)
				}
				got, err := e.RowHistory(heapSwapDB, heapSwapTable, int64(1))
				assertHeapSwapOK(t, err)
				if !reflect.DeepEqual(got, history) {
					t.Fatalf("history changed: %v", got)
				}
				assertHeapSwapOK(t, e.Close())
				checkHeapSwapPath(t, previous, false)
			}
		})
	}
}

func TestRecoveredNestedInKeepsComparisonErrors(t *testing.T) {
	r := recoveredCheck{schema: &TableSchema{Columns: []ColumnSchema{{Name: "qty", Type: "INT"}}}, row: Row{int64(11)}}
	expr, err := parser.ParseCompleteExpression("(qty IN (TRUE)) = FALSE")
	assertHeapSwapOK(t, err)
	if _, err := scalar.Check(expr, r.operand); err == nil || !strings.Contains(err.Error(), "type mismatch") {
		t.Fatalf("expected type mismatch in nested IN, got %v", err)
	}
}
