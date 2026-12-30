package pgwire

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"vaultdb/internal/core/executor"
	"vaultdb/internal/core/metrics"
	"vaultdb/internal/testutil"
)

func TestAcceptancePGWireExtendedRollbackWAL(t *testing.T) {
	dir := t.TempDir()
	store, manager, journal, _, closeStore := testutil.OpenCommitTestDatabaseAt(t, dir)
	srv := NewServer("127.0.0.1:0", store, metrics.New(), manager, executor.NewBroadcaster(), journal, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	dsn := fmt.Sprintf("postgres://postgres@%s/testdb?sslmode=disable", srv.listener.Addr())
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "CREATE TABLE items (id INT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	before, err := journal.Recover()
	if err != nil {
		t.Fatal(err)
	}
	pg := conn.PgConn()
	exec := func(sql, tag string, status byte, params [][]byte) {
		t.Helper()
		result := pg.ExecParams(ctx, sql, params, nil, nil, nil).Read()
		if result.Err != nil || result.CommandTag.String() != tag || pg.TxStatus() != status {
			t.Fatalf("%s: tag %q status %c error %v", sql, result.CommandTag, pg.TxStatus(), result.Err)
		}
	}

	exec("BEGIN", "BEGIN", 'T', nil)
	exec("INSERT INTO items VALUES ($1)", "INSERT 0 1", 'T', [][]byte{[]byte("1")})
	var count int
	if err := conn.QueryRow(ctx, "SELECT COUNT(*) FROM items").Scan(&count); err != nil || count != 1 {
		t.Fatalf("before rollback: count=%d error=%v", count, err)
	}
	exec("ROLLBACK", "ROLLBACK", 'I', nil)
	if err := conn.QueryRow(ctx, "SELECT COUNT(*) FROM items").Scan(&count); err != nil || count != 0 {
		t.Fatalf("after rollback: count=%d error=%v", count, err)
	}
	testutil.RequireCommitWALRecords(t, journal, len(before), false)
	if err := conn.Close(ctx); err != nil {
		t.Fatal(err)
	}
	srv.Stop()
	if err := closeStore(); err != nil {
		t.Fatal(err)
	}
	requirePGWireCommitAfterReopen(t, dir, "[]")
}

func TestPGWireExecParamsRejectsInvalidDMLParameters(t *testing.T) {
	store, manager, journal, _ := testutil.OpenCommitTestDatabase(t)
	srv := NewServer("127.0.0.1:0", store, metrics.New(), manager, executor.NewBroadcaster(), journal, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	dsn := fmt.Sprintf("postgres://postgres@%s/testdb?sslmode=disable", srv.listener.Addr())
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "CREATE TABLE items (id INT PRIMARY KEY, label TEXT)"); err != nil {
		t.Fatal(err)
	}
	pg := conn.PgConn()
	valid := pg.ExecParams(ctx, "INSERT INTO items VALUES (1,$1)", [][]byte{[]byte("original")}, nil, nil, nil).Read()
	if valid.Err != nil || valid.CommandTag.String() != "INSERT 0 1" {
		t.Fatalf("seed unnamed portal: tag %q error %v", valid.CommandTag, valid.Err)
	}
	baseline, err := journal.Recover()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		sql    string
		params [][]byte
	}{
		{name: "missing", sql: "INSERT INTO items VALUES (2,$1)"},
		{name: "extra", sql: "INSERT INTO items VALUES (3,$1)", params: [][]byte{[]byte("extra"), []byte("unused")}},
		{name: "zero_index", sql: "INSERT INTO items VALUES (4,$0)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := pg.ExecParams(ctx, tc.sql, tc.params, nil, nil, nil).Read()
			if result.Err == nil || result.CommandTag.String() != "" || pg.TxStatus() != 'I' {
				t.Errorf("wrong parameter count: tag %q status %c error %v", result.CommandTag, pg.TxStatus(), result.Err)
			}
			var count int
			if err := conn.QueryRow(ctx, "SELECT COUNT(*) FROM items").Scan(&count); err != nil || count != 1 {
				t.Errorf("incorrect INSERT changed rows: count=%d error=%v", count, err)
			}
		})
	}
	t.Run("pipeline", func(t *testing.T) {
		pipeline := pg.StartPipeline(ctx)
		defer pipeline.Close()
		pipeline.SendQueryParams("INSERT INTO items VALUES (6,$1)", nil, nil, nil, nil)
		pipeline.SendQueryParams("INSERT INTO items VALUES (7,$1)", [][]byte{[]byte("discarded")}, nil, nil, nil)
		if err := pipeline.Sync(); err != nil {
			t.Fatal(err)
		}

		var pgErr *pgconn.PgError
		if result, err := pipeline.GetResults(); !errors.As(err, &pgErr) {
			t.Fatalf("want Bind error, got result %T error %v", result, err)
		}
		result, err := pipeline.GetResults()
		if _, ok := result.(*pgconn.PipelineSync); !ok || err != nil || pg.TxStatus() != 'I' {
			t.Fatalf("want idle Sync after failed batch, got result %T error %v status %c", result, err, pg.TxStatus())
		}
		if err := pipeline.Close(); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := conn.QueryRow(ctx, "SELECT COUNT(*) FROM items").Scan(&count); err != nil || count != 1 {
			t.Fatalf("invalid batch wrote rows: count=%d error=%v", count, err)
		}
	})
	testutil.RequireCommitWALRecords(t, journal, len(baseline), false)
}
