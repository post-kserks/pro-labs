package pgwire

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestSQLRolePGWireTransactionAndDDL(t *testing.T) {
	m := newTestAuthManager(t)
	t.Cleanup(m.Close)
	wt := m.GenerateToken("write", "writer")
	rt := m.GenerateToken("read", "reader")
	_, port := startTestServerWith(t, func(s *PGWireServer) { s.AuthManager = m })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	connect := func(t *testing.T, token string) *pgx.Conn {
		t.Helper()
		conn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:%s@127.0.0.1:%d/testdb?sslmode=disable", token, port))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close(context.Background()) })
		return conn
	}
	ok := func(t *testing.T, conn *pgx.Conn, sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	denied := func(t *testing.T, conn *pgx.Conn, sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, pgx.QueryExecModeSimpleProtocol); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("expected permission denied %s: %v", sql, err)
		}
	}
	t.Run("writer", func(t *testing.T) {
		c := connect(t, wt)
		denied(t, c, "CREATE ROLE unauthorized")
		ok(t, c, "CREATE TABLE rbac_t (id INT)")
		ok(t, c, "BEGIN")
		ok(t, c, "INSERT INTO rbac_t VALUES (1)")
		ok(t, c, "COMMIT")
		ok(t, c, "BEGIN")
		ok(t, c, "INSERT INTO rbac_t VALUES (2)")
		ok(t, c, "ROLLBACK")
		var n string
		if err := c.QueryRow(ctx, "SELECT COUNT(*) FROM rbac_t", pgx.QueryExecModeExec).Scan(&n); err != nil || n != "1" {
			t.Fatalf("count=%q err=%v", n, err)
		}
		m.RevokeToken(wt)
		m.AddToken(wt, "reloaded", "writer")
		denied(t, c, "SELECT * FROM rbac_t")
	})
	t.Run("reader", func(t *testing.T) {
		c := connect(t, rt)
		denied(t, c, "CREATE TABLE denied (id INT)")
		ok(t, c, "BEGIN")
		ok(t, c, "SELECT 1")
		ok(t, c, "ROLLBACK")
	})
}
