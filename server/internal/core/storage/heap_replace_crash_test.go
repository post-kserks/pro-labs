package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"vaultdb/internal/core/storage/page"
	"vaultdb/internal/core/wal"
)

const (
	heapSwapDB      = "demo"
	heapSwapTable   = "items"
	heapSwapDirEnv  = "VAULTDB_HEAP_SWAP_TEST_DIR"
	heapSwapOpEnv   = "VAULTDB_HEAP_SWAP_TEST_OP"
	heapSwapStepEnv = "VAULTDB_HEAP_SWAP_TEST_STEP"
	heapSwapExit    = 74
)

var heapSwapOperations = []string{"vacuum", "rename_column", "add_constraint", "add_column", "drop_column"}

func TestHeapReplacementCrash(t *testing.T) {
	if dir := os.Getenv(heapSwapDirEnv); dir != "" {
		e := checkpointDB(t, dir)
		target := heapInstallPhase(os.Getenv(heapSwapStepEnv))
		assertHeapSwapOK(t, performHeapSwap(e, os.Getenv(heapSwapOpEnv), heapInstallHooks{
			reached: func(phase heapInstallPhase) {
				if phase == target {
					os.Exit(heapSwapExit)
				}
			},
		}))
		t.Fatalf("heap replacement completed before reaching %q", target)
	}

	for _, operation := range heapSwapOperations {
		for _, phase := range []heapInstallPhase{heapPreviousRenamed, heapShadowRenamed, heapBeforeOldRemoval} {
			t.Run(operation+"/"+string(phase), func(t *testing.T) {
				dir := t.TempDir()
				live, history := seedHeapSwap(t, dir, operation)
				crashDuringHeapSwap(t, dir, operation, phase)
				published := phase != heapPreviousRenamed
				checkHeapSwapPath(t, live, published)
				checkHeapSwapPath(t, live+previousHeap, true)
				shadow := live + ".rewrite.tmp"
				if operation == "vacuum" {
					shadow = live + ".vacuum"
				}
				checkHeapSwapPath(t, shadow, !published)
				if isColumnRewrite(operation) {
					newHeap := shadow
					if published {
						newHeap = live
					}
					checkRewritePageCount(t, live+previousHeap, operation, false)
					checkRewritePageCount(t, newHeap, operation, true)
				}
				checkHeapSwapAfterReopen(t, dir, live, operation, published, history)
			})
		}
	}
}

func TestHeapReplacementDirectorySyncFailure(t *testing.T) {
	for _, operation := range heapSwapOperations {
		for _, tc := range []struct {
			step                                    string
			failAt                                  int
			failRollback, published, requiresReopen bool
		}{
			{step: "shadow", failAt: 1},
			{step: "after_first_rename", failAt: 2},
			{step: "after_second_rename", failAt: 3, published: true, requiresReopen: true},
			{step: "rollback", failAt: 2, failRollback: true, requiresReopen: true},
		} {
			t.Run(operation+"/"+tc.step, func(t *testing.T) {
				dir := t.TempDir()
				live, history := seedHeapSwap(t, dir, operation)
				e := checkpointDB(t, dir)
				failure := errors.New("injected directory sync failure")
				calls := 0
				err := performHeapSwap(e, operation, heapInstallHooks{
					syncDir: func(path string) error {
						calls++
						if calls == tc.failAt || (tc.failRollback && calls == tc.failAt+1) {
							return failure
						}
						return syncDirectory(path)
					},
				})
				if !errors.Is(err, failure) {
					t.Fatalf("%s: wanted directory sync failure, got %v", tc.step, err)
				}
				checkHeapSwapPath(t, live+previousHeap, tc.published)
				checkHeapSwapPath(t, live+".rewrite.tmp", false)
				checkHeapSwapState(t, e, operation, tc.published, history)
				if tc.requiresReopen {
					if err := e.doCheckpoint(); !errors.Is(err, failure) {
						t.Fatalf("checkpoint after unresolved publication: %v", err)
					}
					row := Row{int64(rewriteRowCount + 1), int64(999)}
					if isColumnRewrite(operation) {
						row = rewriteRow(operation, tc.published, rewriteRowCount+1, 999)
					}
					if _, err := e.InsertRows(heapSwapDB, heapSwapTable, []Row{row}); !errors.Is(err, failure) {
						t.Fatalf("insert after unresolved publication: %v", err)
					}
				}
				assertHeapSwapOK(t, e.Close())
				checkHeapSwapAfterReopen(t, dir, live, operation, tc.published, history)
			})
		}
	}
}

func TestHeapReplacementSchemaSyncFailure(t *testing.T) {
	for _, operation := range []string{"add_column", "drop_column"} {
		t.Run(operation, func(t *testing.T) {
			dir := t.TempDir()
			live, history := seedHeapSwap(t, dir, operation)
			e := checkpointDB(t, dir)
			failure := errors.New("injected staged schema sync failure")
			err := performHeapSwap(e, operation, heapInstallHooks{
				syncRewriteSchema: func(path string, sync func() error) error {
					if filepath.Base(path) == "_schema.json.tmp" {
						return failure
					}
					return sync()
				},
			})
			if !errors.Is(err, failure) {
				t.Fatalf("expected staged schema sync failure, got %v", err)
			}
			checkHeapSwapState(t, e, operation, false, history)
			checkHeapSwapPath(t, live+".rewrite.tmp", false)
			checkHeapSwapPath(t, live+previousHeap, false)
			assertHeapSwapOK(t, e.Close())
			checkHeapSwapAfterReopen(t, dir, live, operation, false, history)
		})
	}
}

func TestHeapReplacementRecoversLegacyRewrite(t *testing.T) {
	const operation = "add_column"
	dir := t.TempDir()
	live, history := seedHeapSwap(t, dir, operation)
	crashDuringHeapSwap(t, dir, operation, heapBeforeOldRemoval)
	path := filepath.Join(live, "_schema.json")
	data, err := os.ReadFile(path)
	assertHeapSwapOK(t, err)
	var schema TableSchema
	assertHeapSwapOK(t, json.Unmarshal(data, &schema))
	data, err = json.Marshal(schema)
	assertHeapSwapOK(t, err)
	assertHeapSwapOK(t, writeDurableFile(path, data))
	checkHeapSwapAfterReopen(t, dir, live, operation, true, history)
}

func TestHeapReplacementPreservesBackupOnCorruption(t *testing.T) {
	for _, tc := range []struct {
		name, operation, file, wantError string
		replacement                      []byte
		truncatePage                     bool
	}{
		{"missing_schema", "add_constraint", "_schema.json", "_schema.json", nil, false},
		{"invalid_schema", "add_constraint", "_schema.json", "read schema", []byte("{"), false},
		{"missing_indexes", "rename_column", ".indexes.json", ".indexes.json", nil, false},
		{"invalid_indexes", "rename_column", ".indexes.json", "read index definitions", []byte("{"), false},
		{"truncated_segment", "vacuum", "0000.heap", "truncated heap segment", []byte{}, false},
		{"damaged_page", "vacuum", "0000.heap", "page checksum mismatch", make([]byte, page.PageSize), false},
		{"truncated_after_add_column", "add_column", "0000.heap", "truncated rewritten heap", nil, true},
		{"truncated_after_drop_column", "drop_column", "0000.heap", "truncated rewritten heap", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			live, history := seedHeapSwap(t, dir, tc.operation)
			crashDuringHeapSwap(t, dir, tc.operation, heapBeforeOldRemoval)
			path := filepath.Join(live, tc.file)
			if tc.truncatePage {
				info, err := os.Stat(path)
				assertHeapSwapOK(t, err)
				assertHeapSwapOK(t, os.Truncate(path, info.Size()-page.PageSize))
			} else {
				assertHeapSwapOK(t, os.Remove(path))
				if tc.replacement != nil {
					assertHeapSwapOK(t, os.WriteFile(path, tc.replacement, 0600))
				}
			}

			for range 2 {
				journal, err := wal.Open(filepath.Join(dir, "checkpoint.wal"))
				assertHeapSwapOK(t, err)
				e, err := NewPageStorageEngine(dir, journal, newTestTxManager())
				assertHeapSwapOK(t, err)
				err = e.RecoverFromWAL()
				assertHeapSwapOK(t, e.Close())
				if err == nil || !strings.Contains(err.Error(), "previous heap retained") || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected recovery error for %s and preserved backup, got %v", tc.file, err)
				}
				checkHeapSwapPath(t, live, true)
				checkHeapSwapPath(t, live+previousHeap, true)
			}
			// With the damaged copy set aside, normal startup restores the
			// previous generation with its original schema, rows and indexes.
			assertHeapSwapOK(t, os.Rename(live, filepath.Join(dir, "damaged")))
			checkHeapSwapAfterReopen(t, dir, live, tc.operation, false, history)
		})
	}
}

func TestHeapReplacementRetainsBothGenerationsOnRecoveryFailure(t *testing.T) {
	const operation = "add_column"
	for _, tc := range []struct {
		name         string
		withWAL      bool
		failTruncate bool
	}{
		{name: "duplicate_unique_with_wal", withWAL: true},
		{name: "duplicate_unique_without_wal"},
		{name: "before_wal_truncate", withWAL: true, failTruncate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			live, history := seedHeapSwap(t, dir, operation)
			crashDuringHeapSwap(t, dir, operation, heapBeforeOldRemoval)
			walBefore := readPendingWAL(t, dir)
			previous := live + previousHeap
			backup := make(map[string][]byte)
			for _, name := range []string{"_schema.json", ".indexes.json", "0000.heap"} {
				data, err := os.ReadFile(filepath.Join(previous, name))
				assertHeapSwapOK(t, err)
				backup[name] = data
			}
			indexPath := filepath.Join(live, ".indexes.json")
			indexBefore, err := os.ReadFile(indexPath)
			assertHeapSwapOK(t, err)
			if !tc.failTruncate {
				defs, err := readIndexDefinitions(indexPath)
				assertHeapSwapOK(t, err)
				// The definition binds to a valid column, but every existing
				// row carries the same value after ADD COLUMN DEFAULT.
				defs = append(defs, indexMetadata{Name: "unique_payload", Column: "payload", Type: "btree", Unique: true})
				data, err := json.Marshal(defs)
				assertHeapSwapOK(t, err)
				assertHeapSwapOK(t, writeDurableFile(indexPath, data))
			}

			fault := errors.New("test: truncate rejected before modifying the file")
			open := func(inject bool) *PageStorageEngine {
				var journal *wal.WAL
				path := filepath.Join(dir, "checkpoint.wal")
				if inject {
					file, err := os.OpenFile(path, os.O_RDWR, 0600)
					assertHeapSwapOK(t, err)
					journal, err = wal.OpenFile(path, &truncateFaultFile{File: file, fault: "before", failure: fault})
					assertHeapSwapOK(t, err)
				} else if tc.withWAL {
					var err error
					journal, err = wal.Open(path)
					assertHeapSwapOK(t, err)
				}
				e, err := NewPageStorageEngine(dir, journal, newTestTxManager())
				assertHeapSwapOK(t, err)
				return e
			}
			e := open(tc.failTruncate)
			err = e.RecoverFromWAL()
			assertHeapSwapOK(t, e.Close())
			if tc.failTruncate {
				if !errors.Is(err, fault) {
					t.Fatalf("expected injected truncate error, got %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "duplicate value for index unique_payload") {
				t.Fatalf("expected index rebuild to reject duplicate payload, got %v", err)
			}
			checkHeapSwapPath(t, live, true)
			checkHeapSwapPath(t, previous, true)
			for name, want := range backup {
				data, err := os.ReadFile(filepath.Join(previous, name))
				assertHeapSwapOK(t, err)
				if !bytes.Equal(data, want) {
					t.Fatalf("recovery altered backup file %s", name)
				}
			}
			walAfter := readPendingWAL(t, dir)
			if !bytes.HasPrefix(walAfter, walBefore) || (!tc.failTruncate && !bytes.Equal(walBefore, walAfter)) {
				t.Fatal("recovery discarded WAL entries after failure")
			}

			assertHeapSwapOK(t, writeDurableFile(indexPath, indexBefore))
			for range 2 {
				e := open(false)
				assertHeapSwapOK(t, e.RecoverFromWAL())
				checkColumnRewriteState(t, e, operation, true, history)
				assertHeapSwapOK(t, e.Close())
				checkHeapSwapPath(t, previous, false)
			}
		})
	}
}

func crashDuringHeapSwap(t *testing.T, dir, operation string, phase heapInstallPhase) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHeapReplacementCrash$")
	cmd.Env = append(os.Environ(), heapSwapDirEnv+"="+dir, heapSwapOpEnv+"="+operation, heapSwapStepEnv+"="+string(phase))
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != heapSwapExit {
		t.Fatalf("child missed %s: %v\n%s", phase, err, out)
	}
}

func seedHeapSwap(t *testing.T, dir, operation string) (live string, history []VersionedRow) {
	t.Helper()
	if isColumnRewrite(operation) {
		return seedColumnRewrite(t, dir, operation)
	}
	e := checkpointDB(t, dir)
	seedCheckpoint(t, e)
	_, err := e.UpdateRows(heapSwapDB, heapSwapTable, []int{0}, map[string]Value{"qty": int64(11)})
	assertHeapSwapOK(t, err)
	_, err = e.InsertRows(heapSwapDB, heapSwapTable, []Row{{int64(2), int64(20)}})
	assertHeapSwapOK(t, err)
	assertHeapSwapOK(t, e.CreateIndexUnique(heapSwapDB, heapSwapTable, "qty_unique", "qty", "BTREE"))
	assertHeapSwapOK(t, e.CreateIndexMultiUnique(heapSwapDB, heapSwapTable, "qty_and_id", []string{"qty", "id"}))
	history, err = e.RowHistory(heapSwapDB, heapSwapTable, int64(1))
	assertHeapSwapOK(t, err)
	if len(history) != 2 || history[0].DeletedTx == 0 || history[1].DeletedTx != 0 {
		t.Fatalf("fixture history: %v", history)
	}
	assertHeapSwapOK(t, e.Close())
	return e.tablePath(heapSwapDB, heapSwapTable), history
}

func performHeapSwap(e *PageStorageEngine, operation string, hooks heapInstallHooks) error {
	switch operation {
	case "vacuum":
		_, err := e.vacuum(heapSwapDB, heapSwapTable, hooks)
		return err
	case "rename_column":
		return e.alterTableRenameColumn(heapSwapDB, heapSwapTable, "qty", "stock", hooks)
	case "add_constraint":
		return e.alterTableAddConstraint(heapSwapDB, heapSwapTable, positiveQuantityConstraint(),
			func(_ *TableSchema, rows []Row, _ *TableSchema, _ []Row) error {
				if !reflect.DeepEqual(rows, []Row{{int64(1), int64(11)}, {int64(2), int64(20)}}) {
					return fmt.Errorf("unexpected constraint validation rows: %v", rows)
				}
				return nil
			}, hooks)
	case "add_column":
		return e.alterTableAddColumn(heapSwapDB, heapSwapTable, rewritePayloadColumn, rewritePayload, hooks)
	case "drop_column":
		return e.alterTableDropColumn(heapSwapDB, heapSwapTable, rewritePayloadColumn.Name, hooks)
	default:
		return fmt.Errorf("unknown heap replacement operation %q", operation)
	}
}

func positiveQuantityConstraint() TableConstraint {
	return TableConstraint{Name: "positive_qty", Type: "CHECK", Expr: "qty > 0"}
}

const rewriteRowCount = 40

var (
	rewritePayload       = strings.Repeat("w", page.PageSize/2)
	rewritePayloadColumn = ColumnSchema{Name: "payload", Type: "TEXT", NotNull: true}
)

func isColumnRewrite(operation string) bool {
	return operation == "add_column" || operation == "drop_column"
}

func rewriteColumns(operation string, published bool) []ColumnSchema {
	id, qty := ColumnSchema{Name: "id", Type: "INT"}, ColumnSchema{Name: "qty", Type: "INT"}
	payload := rewritePayloadColumn
	switch {
	case operation == "drop_column" && !published:
		return []ColumnSchema{id, payload, qty}
	case operation == "add_column" && published:
		defaultValue := Value(rewritePayload)
		payload.Default = &defaultValue
		return []ColumnSchema{id, qty, payload}
	default:
		return []ColumnSchema{id, qty}
	}
}

func rewriteRow(operation string, published bool, id, qty int64) Row {
	switch {
	case operation == "drop_column" && !published:
		return Row{id, rewritePayload, qty}
	case operation == "add_column" && published:
		return Row{id, qty, rewritePayload}
	default:
		return Row{id, qty}
	}
}

func seedColumnRewrite(t *testing.T, dir, operation string) (live string, history []VersionedRow) {
	t.Helper()
	e := checkpointDB(t, dir)
	assertHeapSwapOK(t, e.CreateDatabase(heapSwapDB))
	assertHeapSwapOK(t, e.CreateTable(heapSwapDB, TableSchema{
		Name: heapSwapTable, Columns: rewriteColumns(operation, false),
		Constraints: []TableConstraint{positiveQuantityConstraint()},
	}))
	_, err := e.InsertRows(heapSwapDB, heapSwapTable, []Row{rewriteRow(operation, false, 1, 10)})
	assertHeapSwapOK(t, err)
	_, err = e.UpdateRows(heapSwapDB, heapSwapTable, []int{0}, map[string]Value{"qty": int64(11)})
	assertHeapSwapOK(t, err)
	var rows []Row
	for id := int64(2); id <= rewriteRowCount; id++ {
		rows = append(rows, rewriteRow(operation, false, id, id*10))
	}
	_, err = e.InsertRows(heapSwapDB, heapSwapTable, rows)
	assertHeapSwapOK(t, err)
	assertHeapSwapOK(t, e.CreateIndexUnique(heapSwapDB, heapSwapTable, "qty_unique", "qty", "BTREE"))
	assertHeapSwapOK(t, e.CreateIndexMultiUnique(heapSwapDB, heapSwapTable, "qty_and_id", []string{"qty", "id"}))
	if operation == "drop_column" {
		assertHeapSwapOK(t, e.CreateIndexMultiUnique(heapSwapDB, heapSwapTable, "id_and_payload", []string{"id", "payload"}))
	}
	history, err = e.RowHistory(heapSwapDB, heapSwapTable, int64(1))
	assertHeapSwapOK(t, err)
	if len(history) != 2 || history[0].DeletedTx == 0 || history[1].DeletedTx != 0 {
		t.Fatalf("expected two fixture versions for row 1, got %d", len(history))
	}
	assertHeapSwapOK(t, e.Close())
	live = e.tablePath(heapSwapDB, heapSwapTable)
	checkRewritePageCount(t, live, operation, false)
	return live, history
}

func checkRewritePageCount(t *testing.T, path, operation string, published bool) {
	t.Helper()
	wantPages := 1
	switch {
	case published && operation == "add_column":
		wantPages = rewriteRowCount
	case !published && operation == "drop_column":
		wantPages = rewriteRowCount + 1 // Includes the deleted version of row 1.
	}
	info, err := os.Stat(filepath.Join(path, "0000.heap"))
	assertHeapSwapOK(t, err)
	if info.Size() != int64(wantPages*page.PageSize) {
		t.Fatalf("%s is %d bytes, want %d pages", path, info.Size(), wantPages)
	}
}

func checkColumnRewriteState(t *testing.T, e *PageStorageEngine, operation string, published bool, history []VersionedRow) {
	t.Helper()
	checkRewritePageCount(t, e.tablePath(heapSwapDB, heapSwapTable), operation, published)
	schema, err := e.GetTableSchema(heapSwapDB, heapSwapTable)
	assertHeapSwapOK(t, err)
	if !reflect.DeepEqual(schema.Columns, rewriteColumns(operation, published)) ||
		!reflect.DeepEqual(schema.Constraints, []TableConstraint{positiveQuantityConstraint()}) {
		t.Fatal("rewrite recovered a different column or constraint definition")
	}
	rows, err := e.ReadCurrentRows(heapSwapDB, heapSwapTable)
	assertHeapSwapOK(t, err)
	count, err := e.CountRows(heapSwapDB, heapSwapTable)
	assertHeapSwapOK(t, err)
	if len(rows) != rewriteRowCount || count != rewriteRowCount {
		t.Fatalf("rows read = %d, catalog count = %d, want %d", len(rows), count, rewriteRowCount)
	}
	single, ok := e.GetIndex(heapSwapDB, heapSwapTable, "qty_unique")
	if !ok || !single.IsUnique() || single.Column() != "qty" || single.Type() != "btree" {
		t.Fatalf("unexpected qty_unique definition: %v", single)
	}
	composite, ok := e.GetIndex(heapSwapDB, heapSwapTable, "qty_and_id")
	if !ok || !composite.IsUnique() || composite.Column() != "qty,id" || composite.Type() != "composite" {
		t.Fatalf("unexpected qty_and_id definition: %v", composite)
	}
	removed, ok := e.GetIndex(heapSwapDB, heapSwapTable, "id_and_payload")
	if ok != (operation == "drop_column" && !published) || (ok && (!removed.IsUnique() || removed.Column() != "id,payload")) {
		t.Fatalf("unexpected id_and_payload after %s, published %t: %v", operation, published, removed)
	}
	for pos, row := range rows {
		id := int64(pos + 1)
		qty := id * 10
		if id == 1 {
			qty = 11
		}
		if !reflect.DeepEqual(row, rewriteRow(operation, published, id, qty)) {
			t.Fatalf("unexpected row at position %d", pos)
		}
		if got, ok := single.Lookup(fmt.Sprint(qty)); !ok || !reflect.DeepEqual(got, []int{pos}) {
			t.Fatalf("qty_unique lookup for %d = %v, want [%d]", qty, got, pos)
		}
		if got, ok := composite.Lookup(fmt.Sprintf("%d\x00%d", qty, id)); !ok || !reflect.DeepEqual(got, []int{pos}) {
			t.Fatalf("qty_and_id lookup for %d, %d = %v, want [%d]", qty, id, got, pos)
		}
	}
	positions := []int{0, len(rows) - 1}
	indexedRows, err := e.ReadRowsByPositions(heapSwapDB, heapSwapTable, positions)
	assertHeapSwapOK(t, err)
	if !reflect.DeepEqual(indexedRows, []Row{rows[positions[0]], rows[positions[1]]}) {
		t.Fatal("index positions did not resolve to the current rows")
	}
	versions, err := e.RowHistory(heapSwapDB, heapSwapTable, int64(1))
	assertHeapSwapOK(t, err)
	snapshot, err := e.ReadRowsAsOf(heapSwapDB, heapSwapTable, history[0].CreatedTx)
	assertHeapSwapOK(t, err)
	if published {
		if len(snapshot) != 0 || len(versions) != 1 || versions[0].CreatedTx <= history[1].CreatedTx ||
			versions[0].DeletedTx != 0 || !reflect.DeepEqual(versions[0].Data, rows[0]) {
			t.Fatal("published rewrite did not replace the old row versions")
		}
	} else if !reflect.DeepEqual(versions, history) || !reflect.DeepEqual(snapshot, []Row{history[0].Data}) {
		t.Fatal("unpublished rewrite changed the old row versions")
	}
}

func checkHeapSwapAfterReopen(t *testing.T, dir, live, operation string, published bool, history []VersionedRow) {
	t.Helper()
	for i := 1; i <= 2; i++ {
		t.Run(fmt.Sprintf("reopen_%d", i), func(t *testing.T) {
			e := checkpointDB(t, dir)
			t.Cleanup(func() { assertHeapSwapOK(t, e.Close()) })
			checkHeapSwapState(t, e, operation, published, history)
			for _, suffix := range []string{previousHeap, ".vacuum", ".rewrite.tmp"} {
				checkHeapSwapPath(t, live+suffix, false)
			}
		})
	}
}

func checkHeapSwapState(t *testing.T, e *PageStorageEngine, operation string, published bool, history []VersionedRow) {
	t.Helper()
	if isColumnRewrite(operation) {
		checkColumnRewriteState(t, e, operation, published, history)
		return
	}
	column := "qty"
	if operation == "rename_column" && published {
		column = "stock"
	}
	var constraints []TableConstraint
	if operation == "add_constraint" && published {
		constraints = []TableConstraint{positiveQuantityConstraint()}
	}
	schema, err := e.GetTableSchema(heapSwapDB, heapSwapTable)
	assertHeapSwapOK(t, err)
	wantColumns := []ColumnSchema{{Name: "id", Type: "INT"}, {Name: column, Type: "INT"}}
	if !reflect.DeepEqual(schema.Columns, wantColumns) || !reflect.DeepEqual(schema.Constraints, constraints) {
		t.Fatalf("recovered schema: %+v, want columns %v and constraints %v", schema, wantColumns, constraints)
	}
	rows, err := e.ReadCurrentRows(heapSwapDB, heapSwapTable)
	assertHeapSwapOK(t, err)
	if want := []Row{{int64(1), int64(11)}, {int64(2), int64(20)}}; !reflect.DeepEqual(rows, want) {
		t.Fatalf("current rows = %v, want %v", rows, want)
	}
	versions, err := e.RowHistory(heapSwapDB, heapSwapTable, int64(1))
	assertHeapSwapOK(t, err)
	snapshot, err := e.ReadRowsAsOf(heapSwapDB, heapSwapTable, history[0].CreatedTx)
	assertHeapSwapOK(t, err)
	wantSnapshot := []Row{history[0].Data}
	if operation == "vacuum" && published {
		// With no active snapshot, VACUUM is expected to reclaim the dead version.
		history = history[1:]
		wantSnapshot = nil
	}
	if !reflect.DeepEqual(versions, history) || len(snapshot) != len(wantSnapshot) ||
		(len(wantSnapshot) != 0 && !reflect.DeepEqual(snapshot, wantSnapshot)) {
		t.Fatalf("history = %v, want %v, historical rows = %v, want %v", versions, history, snapshot, wantSnapshot)
	}
	for _, want := range []struct{ name, columns, kind, currentKey, otherKey, deletedKey string }{
		{"qty_unique", column, "btree", "11", "20", "10"},
		{"qty_and_id", column + ",id", "composite", "11\x001", "20\x002", "10\x001"},
	} {
		idx, ok := e.GetIndex(heapSwapDB, heapSwapTable, want.name)
		if !ok || !idx.IsUnique() || idx.Type() != want.kind || idx.Column() != want.columns {
			t.Fatalf("index %s has unexpected definition: %v", want.name, idx)
		}
		for pos, key := range []string{want.currentKey, want.otherKey} {
			if positions, ok := idx.Lookup(key); !ok || !reflect.DeepEqual(positions, []int{pos}) {
				t.Fatalf("index %s key %q returned %v, want [%d]", want.name, key, positions, pos)
			}
		}
		if positions, ok := idx.Lookup(want.deletedKey); ok || len(positions) != 0 {
			t.Fatalf("index %s still contains stale key %q at %v", want.name, want.deletedKey, positions)
		}
	}
}

func checkHeapSwapPath(t *testing.T, path string, exists bool) {
	t.Helper()
	info, err := os.Stat(path)
	if exists && (err != nil || !info.IsDir()) {
		t.Fatalf("expected directory %s, got %v, %v", path, info, err)
	}
	if !exists && !os.IsNotExist(err) {
		t.Fatalf("expected %s to be absent, got %v, %v", path, info, err)
	}
}

func assertHeapSwapOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
