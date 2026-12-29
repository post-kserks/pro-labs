package pgwire

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"vaultdb/internal/core/executor"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
	"vaultdb/internal/core/wal"
)

type auditCountingConn struct {
	net.Conn // Only Write is used by the query handlers.
	wire     bytes.Buffer
	writes   int
}

func (c *auditCountingConn) Write(data []byte) (int, error) {
	c.writes++
	return c.wire.Write(data)
}

func TestPerformanceAuditDataRowWrites(t *testing.T) {
	if os.Getenv("AUDIT_N") == "" {
		t.Skip("AUDIT_N enables performance diagnostics")
	}

	dir := t.TempDir()
	journal, err := wal.Open(filepath.Join(dir, "wal", "audit.wal"))
	if err != nil {
		t.Fatal(err)
	}
	manager := txmanager.NewManager()
	store, err := storage.NewPageStorageEngine(dir, journal, manager)
	if err != nil {
		_ = journal.Close()
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	session := executor.NewSession(store, nil, manager, nil)
	session.SetWAL(journal)
	defer session.Close()
	if err := store.CreateDatabase("wire_audit"); err != nil {
		t.Fatal(err)
	}
	session.SetCurrentDatabase("wire_audit")
	server := &PGWireServer{}

	for _, rowCount := range []int{1, 100, 10000} {
		table := fmt.Sprintf("rows_%d", rowCount)
		ddl, err := session.Parse("CREATE TABLE " + table + " (v INT)")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := session.Execute(ddl); err != nil {
			t.Fatal(err)
		}
		rows := make([]storage.Row, rowCount)
		for i := range rows {
			rows[i] = storage.Row{int64(7)}
		}
		written, err := store.InsertRows("wire_audit", table, rows)
		if err != nil || written != rowCount {
			t.Fatalf("seed %s: inserted %d rows, want %d (err=%v)", table, written, rowCount, err)
		}
		sql := "SELECT v FROM " + table
		stmt, err := session.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}

		t.Run(fmt.Sprintf("simple/%d", rowCount), func(t *testing.T) {
			conn := &auditCountingConn{}
			server.handleSimpleQuery(conn, session, append([]byte(sql), 0))
			auditCheckDataRowWrites(t, conn, rowCount, 6)
		})

		t.Run(fmt.Sprintf("extended/%d", rowCount), func(t *testing.T) {
			conn := &auditCountingConn{}
			portals := map[string]portal{"audit": {Name: "audit", Stmt: stmt}}
			// Execute names the portal and requests unlimited rows.
			server.handleExecute(conn, session, []byte{'a', 'u', 'd', 'i', 't', 0, 0, 0, 0, 0}, portals)
			auditCheckDataRowWrites(t, conn, rowCount, 2)
		})
	}
}

func auditCheckDataRowWrites(t *testing.T, conn *auditCountingConn, wantRows, otherWrites int) {
	t.Helper()
	totalBytes := conn.wire.Len()
	var dataRows, dataBytes int
	for conn.wire.Len() > 0 {
		before := conn.wire.Len()
		typ, payload, err := ReadMessage(&conn.wire)
		if err != nil {
			t.Fatal(err)
		}
		switch typ {
		case 'E':
			t.Fatalf("query returned ErrorResponse: %q", payload)
		case 'D':
			dataRows++
			dataBytes += before - conn.wire.Len()
		}
	}
	// A DataRow with one one-byte text column has a five-byte message
	// header, two-byte column count, four-byte length and one-byte value.
	const bytesPerRow = 5 + 2 + 4 + 1
	if dataRows != wantRows || dataBytes != bytesPerRow*wantRows {
		t.Fatalf("DataRow: frames=%d bytes=%d, want frames=%d bytes=%d", dataRows, dataBytes, wantRows, bytesPerRow*wantRows)
	}
	dataWrites := conn.writes - otherWrites
	if dataWrites != 2*wantRows {
		t.Fatalf("DataRow: write calls=%d, want %d (total writes=%d)", dataWrites, 2*wantRows, conn.writes)
	}
	t.Logf("data_rows=%d data_row_bytes=%d data_row_writes=%d total_bytes=%d total_writes=%d", dataRows, dataBytes, dataWrites, totalBytes, conn.writes)
}
