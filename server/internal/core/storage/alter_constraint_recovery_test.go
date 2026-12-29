package storage

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestAlterAddConstraintRecoversBothHeapSwapStates(t *testing.T) {
	for _, published := range []bool{false, true} {
		name := "before_second_rename"
		if published {
			name = "after_second_rename"
		}
		t.Run(name, func(t *testing.T) {
			require := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			engine := checkpointDB(t, dir)
			seedCheckpoint(t, engine)
			_, err := engine.UpdateRows("demo", "items", []int{0}, map[string]Value{"qty": int64(11)})
			require(err)
			require(engine.CreateIndexUnique("demo", "items", "qty_unique", "qty", "BTREE"))
			history, err := engine.RowHistory("demo", "items", int64(1))
			require(err)
			require(engine.doCheckpoint())

			live := engine.tablePath("demo", "items")
			backup := filepath.Join(dir, "pre-alter")
			require(os.CopyFS(backup, os.DirFS(live)))
			require(engine.AlterTableAddConstraint("demo", "items", TableConstraint{
				Name: "positive_qty", Type: "CHECK", Expr: "qty > 0",
			}, func(_ *TableSchema, rows []Row, _ *TableSchema, _ []Row) error {
				if !reflect.DeepEqual(rows, []Row{{int64(1), int64(11)}}) {
					t.Fatalf("validation snapshot = %v", rows)
				}
				return nil
			}))
			require(engine.Close())

			// Recreate the two directory states at the swap boundary.
			require(os.Rename(backup, live+previousHeap))
			if !published {
				require(os.Rename(live, live+".rewrite.tmp"))
			}

			engine = checkpointDB(t, dir)
			defer engine.Close()
			schema, err := engine.GetTableSchema("demo", "items")
			require(err)
			if published {
				if len(schema.Constraints) != 1 || schema.Constraints[0].Name != "positive_qty" {
					t.Fatalf("new schema was lost: %v", schema.Constraints)
				}
			} else if len(schema.Constraints) != 0 {
				t.Fatalf("unpublished schema became visible: %v", schema.Constraints)
			}
			rows, err := engine.ReadCurrentRows("demo", "items")
			require(err)
			if !reflect.DeepEqual(rows, []Row{{int64(1), int64(11)}}) {
				t.Fatalf("current rows after recovery: %v", rows)
			}
			versions, err := engine.RowHistory("demo", "items", int64(1))
			require(err)
			if !reflect.DeepEqual(versions, history) {
				t.Fatalf("history changed after recovery: got %v, want %v", versions, history)
			}
			if idx, ok := engine.GetIndex("demo", "items", "qty_unique"); !ok || !idx.IsUnique() {
				t.Fatalf("recovered index is missing or not unique: %v", idx)
			}
		})
	}
}
