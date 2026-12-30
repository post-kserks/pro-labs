package httpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTransactionLeaseBoundToBearer(t *testing.T) {
	am := mustAuth(t, true, nil)
	defer am.Close()
	am.SetLocalhostBypass(false)
	owner, other := am.GenerateToken("owner", "admin"), am.GenerateToken("other", "admin")
	srv, _ := newTestServerWithDB(t, am)
	defer srv.sessionPool.Close()
	defer srv.sessions.stop()
	query := func(path, token, sql, id string) *httptest.ResponseRecorder {
		body, err := json.Marshal(map[string]string{"database": "testdb", "query": sql, "session_id": id})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.apiMux().ServeHTTP(rec, req)
		return rec
	}
	start := query("/api/query", owner, "BEGIN", "")
	var response struct {
		ID string `json:"session_id"`
	}
	if start.Code != 200 || json.Unmarshal(start.Body.Bytes(), &response) != nil || response.ID == "" {
		t.Fatalf("begin: %d %s", start.Code, start.Body.String())
	}
	for _, path := range []string{"/api/query", "/api/query/stream"} {
		for _, stmt := range []string{"SELECT * FROM items", "ROLLBACK", "COMMIT"} {
			denied := query(path, other, stmt, response.ID)
			if denied.Code != http.StatusBadRequest || !strings.Contains(denied.Body.String(), "unknown session_id") {
				t.Fatalf("%s %s: %d %s", path, stmt, denied.Code, denied.Body.String())
			}
		}
	}
	if res := query("/api/query", owner, "ROLLBACK", response.ID); res.Code != 200 {
		t.Fatalf("owner lost transaction: %s", res.Body.String())
	}
}

func TestRESTTableInsertUsesSQLConstraints(t *testing.T) {
	srv, store := newTestServerWithDB(t, mustAuth(t, false, nil))
	defer srv.sessionPool.Close()
	defer srv.sessions.stop()
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.apiMux().ServeHTTP(rec, req)
		return rec
	}
	table := "/api/databases/testdb/tables/checked/data"
	schema := post("/api/query", `{"database":"testdb","query":"CREATE TABLE checked (id INT PRIMARY KEY, CHECK (id > 0))"}`)
	if schema.Code != 200 {
		t.Fatal(schema.Body.String())
	}
	if rec := post("/api/query", `{"database":"testdb","query":"INSERT INTO checked VALUES (-1)"}`); rec.Code != 400 {
		t.Fatalf("SQL baseline: %d", rec.Code)
	}
	for _, body := range []string{`[{"id":1},{"id":-1}]`, `[{"id":2},{"id":2}]`, `[{"id":9223372036854775808}]`, `[{"id":2,"typo":1}]`, `[{"id":1}] []`} {
		rec := post(table, body)
		rows, err := store.ReadCurrentRows("testdb", "checked")
		if rec.Code != 400 || err != nil || len(rows) != 0 {
			t.Fatalf("POST %s: code=%d rows=%v err=%v", body, rec.Code, rows, err)
		}
	}
	rec := post(table, `[{"id":9007199254740993}]`)
	rows, err := store.ReadCurrentRows("testdb", "checked")
	if rec.Code != 201 || err != nil || fmt.Sprint(rows) != "[[9007199254740993]]" {
		t.Fatalf("valid POST: code=%d rows=%v err=%v", rec.Code, rows, err)
	}
}
