package pgwire

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"

	"vaultdb/internal/core/executor"
	"vaultdb/internal/core/metrics"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/wal"
	"vaultdb/internal/testutil"
)

func TestPGWireCommitSync(t *testing.T) {
	for _, protocol := range []string{"simple", "extended"} {
		for _, explicit := range []bool{false, true} {
			for _, fail := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/explicit=%t/failure=%t", protocol, explicit, fail), func(t *testing.T) {
					testPGWireCommitSync(t, protocol, explicit, fail, pgKeepConnected)
				})
			}
		}
	}
}

type pgCommitClientAction int

const (
	pgKeepConnected pgCommitClientAction = iota
	pgDisconnectBeforeCommit
	pgDisconnectDuringSync
)

func TestPGWireCommitDisconnect(t *testing.T) {
	for _, protocol := range []string{"simple", "extended"} {
		t.Run(protocol+"/before_commit", func(t *testing.T) {
			testPGWireCommitSync(t, protocol, true, false, pgDisconnectBeforeCommit)
		})
		for _, explicit := range []bool{false, true} {
			for _, fail := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/during_sync/explicit=%t/failure=%t", protocol, explicit, fail), func(t *testing.T) {
					testPGWireCommitSync(t, protocol, explicit, fail, pgDisconnectDuringSync)
				})
			}
		}
	}
}

func testPGWireCommitSync(t *testing.T, protocol string, explicit, fail bool, action pgCommitClientAction) {
	t.Helper()
	dir := t.TempDir()
	store, manager, journal, file, closeStore := testutil.OpenCommitTestDatabaseAt(t, dir)
	srv := NewServer("127.0.0.1:0", store, metrics.New(), manager, executor.NewBroadcaster(), journal, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)

	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", srv.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	disconnect := func() {
		t.Helper()
		if err := conn.(*net.TCPConn).SetLinger(0); err != nil {
			t.Fatal(err)
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	waitForPeer := func() {
		t.Helper()
		poll := time.NewTicker(5 * time.Millisecond)
		defer poll.Stop()
		for srv.activeConns.Load() != 0 {
			select {
			case <-poll.C:
			case <-ctx.Done():
				t.Fatal("PGWire handler did not exit after disconnect")
			}
		}
	}

	reader := bufio.NewReader(conn)
	wire := pgproto3.NewFrontend(reader, conn)
	send := func(messages ...pgproto3.FrontendMessage) {
		t.Helper()
		for _, message := range messages {
			wire.Send(message)
		}
		if err := wire.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	receive := func() pgproto3.BackendMessage {
		t.Helper()
		msg, err := wire.Receive()
		if err != nil {
			t.Fatalf("read PGWire response: %v", err)
		}
		return msg
	}
	expectReady := func(status byte) {
		t.Helper()
		msg := receive()
		if ready, ok := msg.(*pgproto3.ReadyForQuery); !ok || ready.TxStatus != status {
			t.Fatalf("expected ReadyForQuery %c, got %T %+v", status, msg, msg)
		}
	}
	expectComplete := func(msg pgproto3.BackendMessage, tag string) {
		t.Helper()
		if complete, ok := msg.(*pgproto3.CommandComplete); !ok || string(complete.CommandTag) != tag {
			t.Fatalf("expected CommandComplete %q, got %T %+v", tag, msg, msg)
		}
	}

	send(&pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersionNumber, Parameters: map[string]string{
		"user": "postgres", "database": "testdb",
	}})
startup:
	for {
		switch msg := receive().(type) {
		case *pgproto3.ReadyForQuery:
			break startup
		case *pgproto3.ErrorResponse:
			t.Fatalf("startup failed: %+v", msg)
		}
	}
	setup := func(sql string, status byte) {
		t.Helper()
		send(&pgproto3.Query{String: sql})
		msg := receive()
		if _, ok := msg.(*pgproto3.CommandComplete); !ok {
			t.Fatalf("%s: expected CommandComplete, got %T %+v", sql, msg, msg)
		}
		expectReady(status)
	}

	setup("CREATE TABLE items (id INT PRIMARY KEY)", 'I')
	sql, tag := "INSERT INTO items VALUES (1)", "INSERT 0 1"
	txStatus := byte('I')
	if explicit {
		setup("BEGIN", 'T')
		setup(sql, 'T')
		sql, tag = "COMMIT", "COMMIT"
		txStatus = 'T'
	}

	if protocol == "extended" {
		send(&pgproto3.Parse{Query: sql}, &pgproto3.Bind{}, &pgproto3.Sync{})
		msg := receive()
		if _, ok := msg.(*pgproto3.ParseComplete); !ok {
			t.Fatalf("expected ParseComplete, got %T %+v", msg, msg)
		}
		msg = receive()
		if _, ok := msg.(*pgproto3.BindComplete); !ok {
			t.Fatalf("expected BindComplete, got %T %+v", msg, msg)
		}
		expectReady(txStatus)
	}
	if action == pgDisconnectBeforeCommit {
		disconnect()
		waitForPeer()
		testutil.RequireCommitWALRecords(t, journal, 0, false)
		if err := closeStore(); err != nil {
			t.Fatal(err)
		}
		requirePGWireCommitAfterReopen(t, dir, "[]")
		return
	}

	var syncErr error
	if fail {
		syncErr = errors.New("injected WAL sync failure")
	}
	entered, release := file.BlockNextSync(syncErr)
	defer release()
	if protocol == "simple" {
		send(&pgproto3.Query{String: sql})
	} else {
		send(&pgproto3.Execute{}, &pgproto3.Sync{})
	}

	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("PGWire command did not reach WAL Sync")
	}

	// Inspect the socket rather than waiting for the client to consume
	// ReadyForQuery. An early CommandComplete already acknowledges success.
	if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if data, err := reader.Peek(1); err == nil {
		t.Fatalf("PGWire sent message %q while WAL Sync was blocked", data[0])
	} else if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read while WAL Sync was blocked: %v", err)
	}
	if err := conn.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}

	if action == pgDisconnectDuringSync {
		disconnect()
		if active := srv.activeConns.Load(); active != 1 {
			t.Fatalf("server released connection during Sync: active=%d", active)
		}
		release()
		waitForPeer()
		if fail {
			if err := storage.CheckHealthy(store); !errors.Is(err, wal.ErrCommitUnknown) || !errors.Is(err, syncErr) {
				t.Fatalf("disconnect hid unknown commit outcome: %v", err)
			}
		} else if n := journal.UnsyncedRecords(); n != 0 {
			t.Fatalf("disconnected command left %d pending WAL records", n)
		}
		testutil.RequireCommitWALRecords(t, journal, 0, true)
		if err := closeStore(); err != nil {
			t.Fatal(err)
		}
		requirePGWireCommitAfterReopen(t, dir, "[[1]]")
		return
	}
	release()

	first := receive()
	if fail {
		failed, ok := first.(*pgproto3.ErrorResponse)
		if !ok || !strings.Contains(failed.Message, "commit outcome unknown") || !strings.Contains(failed.Message, syncErr.Error()) {
			t.Fatalf("expected ErrorResponse for an unknown commit outcome, got %T %+v", first, first)
		}
	} else {
		expectComplete(first, tag)
		if n := journal.UnsyncedRecords(); n != 0 {
			t.Fatalf("PGWire acknowledged %d pending WAL records", n)
		}
	}
	// ErrorResponse must be followed by ReadyForQuery with no CommandComplete.
	expectReady('I')
	if fail {
		send(&pgproto3.Query{String: "INSERT INTO items VALUES (2)"})
		msg := receive()
		if failed, ok := msg.(*pgproto3.ErrorResponse); !ok || !strings.Contains(failed.Message, "commit outcome unknown") {
			t.Fatalf("write after failed Sync: %T %+v", msg, msg)
		}
		expectReady('I')
	}
	testutil.RequireCommitWALRecords(t, journal, 0, true)
}

func requirePGWireCommitAfterReopen(t *testing.T, dir, want string) {
	t.Helper()
	for attempt := 1; attempt <= 2; attempt++ {
		t.Run(fmt.Sprintf("reopen_%d", attempt), func(t *testing.T) {
			store, manager, _ := testutil.ReopenCommitTestDatabase(t, dir)
			session := executor.NewSession(store, metrics.New(), manager, executor.NewBroadcaster())
			t.Cleanup(session.Close)
			session.SetCurrentDatabase("testdb")
			for _, sql := range []string{"SELECT id FROM items", "SELECT id FROM items WHERE id = 1"} {
				result := executor.ExecuteSQL(t, session, sql)
				if got := fmt.Sprint(result.Rows); got != want {
					t.Fatalf("%s after reopen %d: want %s, got %s", sql, attempt, want, got)
				}
			}
		})
	}
}

func TestPGWireExtendedTransactionControl(t *testing.T) {
	_, port := startTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres@127.0.0.1:%d/testdb?sslmode=disable", port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "CREATE TABLE items (id INT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}

	pgConn := conn.PgConn()
	exec := func(sql, tag string, status byte) {
		t.Helper()
		result := pgConn.ExecParams(ctx, sql, nil, nil, nil, nil).Read()
		if result.Err != nil || result.CommandTag.String() != tag || pgConn.TxStatus() != status {
			t.Fatalf("%s: tag %q, status %c, error %v", sql, result.CommandTag, pgConn.TxStatus(), result.Err)
		}
	}
	exec("BEGIN", "BEGIN", 'T')
	if _, err := conn.Exec(ctx, "INSERT INTO items VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	exec("ROLLBACK", "ROLLBACK", 'I')
	var count int
	if err := conn.QueryRow(ctx, "SELECT COUNT(*) FROM items").Scan(&count); err != nil || count != 0 {
		t.Fatalf("after rollback: row count %d, error %v", count, err)
	}
}
