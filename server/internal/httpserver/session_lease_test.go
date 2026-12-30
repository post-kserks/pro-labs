package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"vaultdb/internal/core/executor"
	"vaultdb/internal/pool"
)

func leaseTestServer(t *testing.T) *Server {
	t.Helper()
	srv, _ := newTestServerWithDB(t, mustAuth(t, false, nil))
	srv.sessionPool.Close()
	srv.cfg.MaxRows = 2
	srv.cfg.QueryTimeoutSec = 1
	srv.sessionPool = pool.NewSessionPool(func() *executor.Session { return srv.newSession() }, 1, 1, time.Minute)
	t.Cleanup(srv.sessionPool.Close)
	t.Cleanup(srv.sessions.stop)
	return srv
}

func leaseRequest(srv *Server, ctx context.Context, path, sql string) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"database":"testdb","query":%q}`, sql)
	if path == "/api/batch" {
		body = fmt.Sprintf(`{"database":"testdb","queries":[{"query":%q}]}`, sql)
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.apiMux().ServeHTTP(rec, req)
	return rec
}

func leaseRows(t *testing.T, path string, rec *httptest.ResponseRecorder) int {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("%s status %d: %s", path, rec.Code, rec.Body)
	}
	if path == "/api/query/stream" {
		return strings.Count(rec.Body.String(), "event: row\n")
	}
	var payload struct {
		Rows    [][]interface{} `json:"rows"`
		Results []struct {
			Status string
			Rows   [][]interface{}
		} `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if path == "/api/batch" {
		if len(payload.Results) != 1 || payload.Results[0].Status != "ok" {
			t.Fatalf("batch: %s", rec.Body)
		}
		return len(payload.Results[0].Rows)
	}
	return len(payload.Rows)
}

func TestHTTPLeaseKeepsServerLimits(t *testing.T) {
	for _, path := range []string{"/api/query", "/api/batch", "/api/query/stream"} {
		t.Run(path, func(t *testing.T) {
			srv := leaseTestServer(t)
			for i := 0; i < 2; i++ {
				n := leaseRows(t, path, leaseRequest(srv, context.Background(), path, "SELECT * FROM items"))
				if n != 2 {
					t.Fatalf("request %d returned %d rows, configured max_rows=2", i+1, n)
				}
			}
		})
	}
}

func TestHTTPLeaseCancelledWhileWaiting(t *testing.T) {
	for _, path := range []string{"/api/query", "/api/batch", "/api/query/stream"} {
		t.Run(path, func(t *testing.T) {
			srv := leaseTestServer(t)
			// Warm the same one-slot pool so this also exercises Reset.
			if n := leaseRows(t, path, leaseRequest(srv, context.Background(), path, "SELECT * FROM items")); n != 2 {
				t.Fatal(n)
			}
			leave, err := srv.txm.EnterStatement(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			held := true
			defer func() {
				if held {
					leave()
				}
			}()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- leaseRequest(srv, ctx, path, "SELECT * FROM items") }()
			deadline := time.After(2 * time.Second)
			for srv.sessionPool.Stats().Active != 1 {
				select {
				case <-deadline:
					t.Fatal("request did not rent a session")
				case <-time.After(time.Millisecond):
				}
			}
			cancel()
			select {
			case rec := <-done:
				if !strings.Contains(rec.Body.String(), "context canceled") {
					t.Fatalf("missing cancellation: %s", rec.Body)
				}
			case <-time.After(400 * time.Millisecond):
				leave()
				held = false
				<-done
				t.Fatal("cancelled request held lease while publication was blocked")
			}
			if got := srv.sessionPool.Stats(); got.Active != 0 || got.Idle != 1 {
				t.Fatalf("quota leaked: %+v", got)
			}
			leave()
			held = false
			if n := leaseRows(t, path, leaseRequest(srv, context.Background(), path, "SELECT * FROM items")); n != 2 {
				t.Fatalf("reused session: rows=%d", n)
			}
		})
	}
}

func TestHTTPLeaseConfiguredTimeoutAfterReuse(t *testing.T) {
	for _, path := range []string{"/api/query", "/api/batch", "/api/query/stream"} {
		t.Run(path, func(t *testing.T) {
			srv := leaseTestServer(t)
			leaseRows(t, path, leaseRequest(srv, context.Background(), path, "SELECT * FROM items"))
			leave, err := srv.txm.EnterStatement(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			held := true
			defer func() {
				if held {
					leave()
				}
			}()
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- leaseRequest(srv, context.Background(), path, "SELECT * FROM items") }()
			select {
			case rec := <-done:
				if !strings.Contains(rec.Body.String(), "deadline exceeded") {
					t.Fatalf("expected configured timeout: %s", rec.Body)
				}
			case <-time.After(3 * time.Second):
				leave()
				held = false
				<-done
				t.Fatal("configured query timeout lost after reuse")
			}
			if got := srv.sessionPool.Stats(); got.Active != 0 || got.Idle != 1 {
				t.Fatalf("quota leaked: %+v", got)
			}
		})
	}
}
