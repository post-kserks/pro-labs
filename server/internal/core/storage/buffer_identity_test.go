package storage

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"unique"

	"vaultdb/internal/core/storage/page"
)

// Use real paths including the random test directory. Failure to construct a
// collision is a fixture failure, never a successful isolation check.
func collidingTables(t *testing.T, e *PageStorageEngine) [2]string {
	t.Helper()
	seen := make(map[uint32]string)
	r := rand.New(rand.NewSource(42))
	for range 1000000 {
		name := fmt.Sprintf("table_%016x", r.Uint64())
		hash := tableIDFromPath(e.tablePath("d", name))
		if first, ok := seen[hash]; ok && first != name {
			return [2]string{first, name}
		}
		seen[hash] = name
	}
	t.Fatal("no collision in fixture")
	return [2]string{}
}

func TestBufferTableIdentity(t *testing.T) {
	dir := t.TempDir()
	open := func() *PageStorageEngine {
		e, err := NewPageStorageEngine(dir, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := open()
	defer func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	}()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reopen := func() { must(e.Close()); e = open() }
	must(e.CreateDatabase("d"))
	pair := collidingTables(t, e)
	create := func(name string) {
		must(e.CreateTable("d", TableSchema{Name: name, Columns: []ColumnSchema{{Name: "v", Type: "INT"}}}))
	}
	add := func(name string, v int64) {
		n, err := e.InsertRows("d", name, []Row{{v}})
		must(err)
		if n != 1 {
			t.Fatal(n)
		}
	}
	check := func(name string, want ...int64) {
		t.Helper()
		rows, err := e.ReadCurrentRows("d", name)
		must(err)
		expected := make([]Row, len(want))
		for i, v := range want {
			expected[i] = Row{v}
		}
		if !reflect.DeepEqual(rows, expected) {
			t.Fatalf("%s: got %v, want %v", name, rows, expected)
		}
	}
	a, b := pair[0], pair[1]
	create(a)
	create(b)
	add(a, 1)
	add(b, 2)
	check(a, 1)
	check(b, 2)
	reopen()
	check(b, 2)
	check(a, 1)
	add(a, 3)
	must(e.DropTable("d", b))
	create(b)
	add(b, 4)
	check(a, 1, 3)
	check(b, 4)
	reopen()
	check(a, 1, 3)
	check(b, 4)
}

func TestLocalTupleAddress(t *testing.T) {
	table := &pageTable{tableID: 99, heapKey: unique.Make("a")}
	if n := reflect.TypeOf(tupleAddress{}).Size(); n > 8 {
		t.Fatalf("tupleAddress grew to %d bytes", n)
	}
	for _, pid := range []page.PageID{table.pageIDAt(page.PagesPerSegment - 1), table.pageIDAt(page.PagesPerSegment), {HeapKey: table.heapKey, TableID: table.tableID, SegmentNo: 65535, PageNo: 4294967295}} {
		for _, slot := range []uint16{0, 1, 65535} {
			if got := addressOf(pid, slot).resolve(table); got.PID != pid || got.Slot != slot {
				t.Fatalf("roundtrip of %v/%d: %v", pid, slot, got)
			}
		}
	}
}
