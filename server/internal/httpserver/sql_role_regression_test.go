package httpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSQLRoleHTTPTransactionAndDDL(t *testing.T) {
	m := mustAuth(t, true, nil)
	t.Cleanup(m.Close)
	m.SetLocalhostBypass(false)
	m.AddToken("r", "reader", "reader")
	m.AddToken("w", "writer", "writer")
	srv, _ := newTestServerWithDB(t, m)
	mux := srv.apiMux()
	do := func(token, sql, id string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(fmt.Sprintf(`{"database":"testdb","query":%q,"session_id":%q}`, sql, id)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		return rec
	}
	ok := func(t *testing.T, token, sql, id string) *httptest.ResponseRecorder {
		t.Helper()
		w := do(token, sql, id)
		if w.Code != 200 {
			t.Fatalf("%s %s: %d %s", token, sql, w.Code, w.Body.String())
		}
		return w
	}
	deny := func(t *testing.T, token, sql string) {
		t.Helper()
		w := do(token, sql, "")
		if !strings.Contains(w.Body.String(), "permission denied") {
			t.Errorf("%s unexpectedly allowed %s: %d %s", token, sql, w.Code, w.Body.String())
		}
	}
	tx := func(t *testing.T, role string) string {
		t.Helper()
		var v struct {
			ID string `json:"session_id"`
		}
		w := ok(t, role, "BEGIN", "")
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.ID == "" {
			t.Fatalf("missing session id: %v %s", err, w.Body.String())
		}
		return v.ID
	}
	t.Run("reader still cannot modify schema or data", func(t *testing.T) {
		for _, sql := range []string{"CREATE TABLE roles_t (id INT)", "DROP TABLE items", "ALTER TABLE items ADD COLUMN x INT", "CREATE INDEX r_idx ON items (id)", "INSERT INTO items VALUES (97,'x',1)", "CREATE ROLE intruder"} {
			deny(t, "r", sql)
		}
	})
	t.Run("writer cannot administer", func(t *testing.T) {
		for _, sql := range []string{"CREATE DATABASE forbidden", "CREATE ROLE intruder", "CREATE VIEW v AS SELECT id FROM items", "CREATE TRIGGER tr AFTER INSERT ON items BEGIN SELECT 1; END;"} {
			deny(t, "w", sql)
		}
	})
	t.Run("writer DDL and transaction", func(t *testing.T) {
		for _, sql := range []string{"CREATE TABLE roles_t (id INT)", "ALTER TABLE roles_t ADD COLUMN note TEXT", "CREATE INDEX roles_idx ON roles_t (id)", "DROP INDEX roles_idx"} {
			ok(t, "w", sql, "")
		}
		id := tx(t, "w")
		ok(t, "w", "INSERT INTO roles_t VALUES (1,'keep')", id)
		ok(t, "w", "SAVEPOINT s1", id)
		ok(t, "w", "INSERT INTO roles_t VALUES (2,'undo')", id)
		ok(t, "w", "ROLLBACK TO SAVEPOINT s1", id)
		ok(t, "w", "RELEASE SAVEPOINT s1", id)
		ok(t, "w", "COMMIT", id)
		var out struct {
			Rows [][]any `json:"rows"`
		}
		w := ok(t, "r", "SELECT id FROM roles_t", "")
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Rows) != 1 || fmt.Sprint(out.Rows[0][0]) != "1" {
			t.Fatalf("wrong committed rows: %s (%v)", w.Body.String(), err)
		}
		ok(t, "w", "DROP TABLE roles_t", "")
	})
	t.Run("reader can transact but cannot write", func(t *testing.T) {
		id := tx(t, "r")
		ok(t, "r", "SELECT id FROM items", id)
		ok(t, "r", "ROLLBACK", id)
		id = tx(t, "r")
		w := do("r", "DELETE FROM items", id)
		if !strings.Contains(w.Body.String(), "permission denied") {
			t.Errorf("reader modified data: %s", w.Body.String())
		}
		ok(t, "r", "SELECT id FROM items", "")
	})
}
