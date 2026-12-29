package pgwire

import (
	"net"
	"testing"
	"time"

	"vaultdb/internal/core/executor"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
)

func TestPGWireTransactionIsolationStatus(t *testing.T) {
	manager := txmanager.NewManager()
	store, err := storage.NewPageStorageEngine(t.TempDir(), nil, manager)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	session := executor.NewSession(store, nil, manager, nil)
	defer session.Close()
	server := &PGWireServer{}
	client, wire := net.Pipe()
	defer client.Close()
	defer wire.Close()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	_ = wire.SetDeadline(time.Now().Add(5 * time.Second))

	for _, step := range []struct {
		sql     string
		status  byte
		wantErr bool
	}{
		{sql: "BEGIN ISOLATION LEVEL READ UNCOMMITTED", status: 'I', wantErr: true},
		{sql: "BEGIN TRANSACTION ISOLATION LEVEL SERIALIZABLE", status: 'T'},
		{sql: "ROLLBACK", status: 'I'},
		{sql: "BEGIN ISOLATION LEVEL READ COMMITTED", status: 'T'},
		{sql: "COMMIT", status: 'I'},
	} {
		go server.handleSimpleQuery(wire, session, append([]byte(step.sql), 0))
		tag, payload, err := ReadMessage(client)
		if err != nil {
			t.Fatalf("%s: %v", step.sql, err)
		}
		if (step.wantErr && tag != 'E') || (!step.wantErr && tag != 'C') {
			t.Fatalf("%s: unexpected response tag %q: %q", step.sql, tag, payload)
		}
		tag, payload, err = ReadMessage(client)
		if err != nil || tag != 'Z' || len(payload) != 1 || payload[0] != step.status {
			t.Fatalf("%s: ReadyForQuery %q %q, want status %q (err=%v)", step.sql, tag, payload, step.status, err)
		}
	}
}
