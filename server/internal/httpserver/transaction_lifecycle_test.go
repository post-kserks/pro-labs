package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"vaultdb/internal/core/txmanager"
)

func acceptanceHTTPBody(sql, id string) string {
	return fmt.Sprintf(`{"database":"testdb","query":%q,"session_id":%q}`, sql, id)
}

func acceptanceHTTPCall(h http.Handler, path, sql, id string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(acceptanceHTTPBody(sql, id)))
	r.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(w, r)
	return w
}

func acceptanceHTTPBegin(t *testing.T, h http.Handler, sql string) string {
	t.Helper()
	w := acceptanceHTTPCall(h, "/api/query", sql, "")
	var out struct {
		ID string `json:"session_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != http.StatusOK || err != nil || out.ID == "" {
		t.Fatalf("%s: HTTP %d %s (parse error: %v)", sql, w.Code, w.Body, err)
	}
	return out.ID
}

// SSE BEGIN is already accepted by the HTTP stream contract. Its successful
// completion must return the identifier for the session it keeps rented.
func TestAcceptanceHTTPStreamBeginReturnsLeaseID(t *testing.T) {
	srv := leaseTestServer(t)
	h := srv.apiMux()
	w := acceptanceHTTPCall(h, "/api/query/stream", "BEGIN", "")
	if w.Code != http.StatusOK {
		t.Fatalf("BEGIN: HTTP %d %s", w.Code, w.Body)
	}
	var out struct {
		ID string `json:"session_id"`
	}
	for _, event := range strings.Split(w.Body.String(), "\n\n") {
		if data, ok := strings.CutPrefix(event, "event: done\ndata: "); ok {
			if err := json.Unmarshal([]byte(data), &out); err != nil {
				t.Fatalf("invalid done event %q: %v", event, err)
			}
			break
		}
	}
	if out.ID == "" {
		t.Fatalf("SSE BEGIN created an unusable lease: pool=%+v body=%q", srv.sessionPool.Stats(), w.Body)
	}
	if second := acceptanceHTTPCall(h, "/api/query", "BEGIN", ""); second.Code != http.StatusServiceUnavailable {
		t.Fatalf("one-slot pool allowed second lease: HTTP %d %s", second.Code, second.Body)
	}
	if w := acceptanceHTTPCall(h, "/api/query", "ROLLBACK", out.ID); w.Code != http.StatusOK {
		t.Fatalf("cannot use SSE lease ID: HTTP %d %s", w.Code, w.Body)
	}
	if stats := srv.sessionPool.Stats(); stats.Active != 0 || stats.Idle != 1 {
		t.Fatalf("after rollback: %+v", stats)
	}
}

func TestAcceptanceHTTPSessionTerminationAndReuse(t *testing.T) {
	for _, path := range []string{"/api/query", "/api/query/stream"} {
		for _, cause := range []string{"sql_error", "query_timeout", "idle_expiry"} {
			t.Run(path+"/"+cause, func(t *testing.T) {
				srv := leaseTestServer(t)
				h := srv.apiMux()
				id := acceptanceHTTPBegin(t, h, "BEGIN ISOLATION LEVEL READ COMMITTED")
				session := srv.sessions.get(id).session
				if tx := session.GetActiveTx(); tx == nil || tx.Isolation != txmanager.ReadCommitted {
					t.Fatalf("first transaction has unexpected isolation: %+v", tx)
				}
				for _, sql := range []string{"SET synchronous_commit = 'off'", "INSERT INTO items VALUES (100,'buffered',1.0)"} {
					if w := acceptanceHTTPCall(h, path, sql, id); w.Code != http.StatusOK {
						t.Fatalf("%s: HTTP %d %s", sql, w.Code, w.Body)
					}
				}
				if got := session.GetVariable("synchronous_commit"); got != "off" {
					t.Fatalf("first session setting %q, want off", got)
				}
				if w := acceptanceHTTPCall(h, path, "SELECT id FROM items WHERE id = 100", id); leaseRows(t, path, w) != 1 {
					t.Fatal("transaction cannot read the buffered row")
				}

				switch cause {
				case "sql_error":
					w := acceptanceHTTPCall(h, path, "SELECT id FROM missing_items", id)
					if w.Code < 400 || !strings.Contains(w.Body.String(), "missing_items") {
						t.Fatalf("expected execution error: HTTP %d %s", w.Code, w.Body)
					}
				case "query_timeout":
					leave, err := srv.txm.EnterStatement(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					w := func() *httptest.ResponseRecorder {
						defer leave()
						return acceptanceHTTPCall(h, path, "SELECT id FROM items", id)
					}()
					if w.Code < 400 || !strings.Contains(w.Body.String(), "deadline exceeded") {
						t.Fatalf("expected statement timeout: HTTP %d %s", w.Code, w.Body)
					}
				case "idle_expiry":
					srv.sessions.mu.Lock()
					srv.sessions.sessions[id].lastAccess = time.Now().Add(-2 * sessionIdleTimeout)
					srv.sessions.mu.Unlock()
					srv.sessions.cleanup()
				}

				if srv.sessions.get(id) != nil || session.IsInTx() || len(srv.txm.ActiveTxs) != 0 {
					t.Fatal("terminated transaction remains registered")
				}
				if stats := srv.sessionPool.Stats(); stats.Active != 0 || stats.Idle != 1 {
					t.Fatalf("terminal path did not return exactly one lease: %+v", stats)
				}
				if w := acceptanceHTTPCall(h, path, "ROLLBACK", id); w.Code != http.StatusBadRequest {
					t.Fatalf("terminated ID remained usable: HTTP %d %s", w.Code, w.Body)
				}

				nextID := acceptanceHTTPBegin(t, h, "BEGIN")
				next := srv.sessions.get(nextID).session
				if next != session {
					t.Fatal("test did not reuse the original session")
				}
				if tx := next.GetActiveTx(); tx == nil || tx.Isolation != txmanager.RepeatableRead || next.GetVariable("synchronous_commit") != "on" {
					t.Fatalf("previous transaction settings survived reuse: tx=%+v synchronous_commit=%q", tx, next.GetVariable("synchronous_commit"))
				}
				if w := acceptanceHTTPCall(h, path, "SELECT id FROM items WHERE id = 100", nextID); leaseRows(t, path, w) != 0 {
					t.Fatal("buffered row survived rollback")
				}
				if w := acceptanceHTTPCall(h, path, "ROLLBACK", nextID); w.Code != http.StatusOK {
					t.Fatalf("second transaction rollback: HTTP %d %s", w.Code, w.Body)
				}
			})
		}
	}
}

// Exercise the production HTTP Start shutdown path with a busy explicit
// transaction and a saturated pool. The statement waits at the publication
// barrier and must time out, roll back and release its lease during shutdown.
func TestAcceptanceHTTPShutdownWithExhaustedPool(t *testing.T) {
	srv := leaseTestServer(t)
	srv.cfg.Host = "127.0.0.1"
	srv.cfg.Port = freePort(t)
	srv.cfg.MonitorPort = 0
	srv.cfg.QueryTimeoutSec = 2
	base := "http://127.0.0.1:" + strconv.Itoa(srv.cfg.Port)

	id := acceptanceHTTPBegin(t, srv.apiMux(), "BEGIN")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- srv.Start(ctx) }()

	bound, cancelRequests := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancelRequests()
	client := &http.Client{Timeout: 4 * time.Second}
	defer client.CloseIdleConnections()

	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	ready, err := http.NewRequestWithContext(bound, http.MethodGet, base+"/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	for {
		resp, err := client.Do(ready)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		select {
		case err := <-stopped:
			t.Fatalf("HTTP server exited before ready: %v", err)
		case <-poll.C:
		case <-bound.Done():
			t.Fatal("HTTP server did not start")
		}
	}

	leave, err := srv.txm.EnterStatement(bound)
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	type reply struct {
		status int
		body   string
		err    error
	}
	query := func(sql, id string) reply {
		r, err := http.NewRequestWithContext(bound, http.MethodPost, base+"/api/query", strings.NewReader(acceptanceHTTPBody(sql, id)))
		if err != nil {
			return reply{err: err}
		}
		r.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(r)
		if err != nil {
			return reply{err: err}
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return reply{status: resp.StatusCode, body: string(body), err: err}
	}
	active := make(chan reply, 1)
	go func() { active <- query("SELECT id FROM items", id) }()
	for {
		srv.sessions.mu.Lock()
		entry := srv.sessions.sessions[id]
		busy := entry != nil && entry.busy
		srv.sessions.mu.Unlock()
		if busy {
			break
		}
		select {
		case <-poll.C:
		case <-bound.Done():
			t.Fatal("request did not acquire the transaction")
		}
	}
	if res := query("SELECT id FROM items", ""); res.err != nil || res.status != http.StatusServiceUnavailable {
		t.Fatalf("unrelated request was admitted to an exhausted pool: %+v", res)
	}

	cancel()
	select {
	case res := <-active:
		if res.err != nil || res.status < 400 || !strings.Contains(res.body, "deadline exceeded") {
			t.Fatalf("busy request did not time out during shutdown: %+v", res)
		}
	case <-bound.Done():
		t.Fatal("busy request did not complete")
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-bound.Done():
		t.Fatal("HTTP server did not shut down")
	}
	if got := srv.sessionPool.Stats(); got.Active != 0 || got.Idle != 0 {
		t.Fatalf("leases survived shutdown: %+v", got)
	}
	if srv.sessions.get(id) != nil || len(srv.txm.ActiveTxs) != 0 {
		t.Fatal("transaction survived shutdown")
	}
}

func TestHTTPInvalidSQLReleasesOwnedLease(t *testing.T) {
	for _, tc := range []struct{ path, sql, params string }{
		{"/api/query", "SELECT (", ""},
		{"/api/query/stream", "SELECT (", ""},
		{"/api/query/stream", "SELECT id FROM items WHERE id = $1", ""},
		{"/api/query", "SELECT id FROM items WHERE id = $2", `,"params":["1"]`},
	} {
		t.Run(tc.path+"/"+tc.sql, func(t *testing.T) {
			srv := leaseTestServer(t)
			h := srv.apiMux()
			id := acceptanceHTTPBegin(t, h, "BEGIN")
			body := strings.TrimSuffix(acceptanceHTTPBody(tc.sql, id), "}") + tc.params + "}"
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			h.ServeHTTP(w, r)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected rejected SQL, got %d: %s", w.Code, w.Body)
			}
			if stats := srv.sessionPool.Stats(); stats.Active != 0 || stats.Idle != 1 || srv.sessions.get(id) != nil || len(srv.txm.ActiveTxs) != 0 {
				t.Fatalf("invalid statement retained lease: %+v", stats)
			}
		})
	}
}

type failedBeginStream struct{ *httptest.ResponseRecorder }

func (w failedBeginStream) FlushError() error { return io.ErrClosedPipe }

type failedBeginJSON struct{ *httptest.ResponseRecorder }

func (w failedBeginJSON) Write(p []byte) (int, error) {
	// Retain the attempted response so the test can check the exact ID.
	_, _ = w.ResponseRecorder.Write(p)
	return 0, io.ErrClosedPipe
}

func TestHTTPJSONBeginWriteFailure(t *testing.T) {
	srv := leaseTestServer(t)
	h := srv.apiMux()
	r := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(acceptanceHTTPBody("BEGIN", "")))
	r.Header.Set("Content-Type", "application/json")
	w := failedBeginJSON{httptest.NewRecorder()}
	h.ServeHTTP(w, r)
	var attempted struct {
		ID string `json:"session_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &attempted); err != nil || attempted.ID == "" {
		t.Fatalf("no session ID in attempted BEGIN response: %q, error %v", w.Body, err)
	}
	if stats := srv.sessionPool.Stats(); stats.Active != 0 || stats.Idle != 1 || srv.sessions.get(attempted.ID) != nil || len(srv.txm.ActiveTxs) != 0 {
		t.Fatalf("failed delivery leaked session: %+v", stats)
	}
	newID := acceptanceHTTPBegin(t, h, "BEGIN")
	if got := acceptanceHTTPCall(h, "/api/query", "ROLLBACK", newID); got.Code != http.StatusOK {
		t.Fatalf("rollback after reusing lease: HTTP %d %s", got.Code, got.Body)
	}
}

func TestHTTPStreamBeginFlushFailure(t *testing.T) {
	srv := leaseTestServer(t)
	r := httptest.NewRequest(http.MethodPost, "/api/query/stream", strings.NewReader(acceptanceHTTPBody("BEGIN", "")))
	r.Header.Set("Content-Type", "application/json")
	srv.apiMux().ServeHTTP(failedBeginStream{httptest.NewRecorder()}, r)
	if stats := srv.sessionPool.Stats(); stats.Active != 0 || stats.Idle != 1 || len(srv.txm.ActiveTxs) != 0 {
		t.Fatalf("failed delivery leaked session: %+v", stats)
	}
}

// A closed socket does not mean that the statement using storage has returned.
func TestHTTPDrainJoinsHandlerAfterTimeout(t *testing.T) {
	var drain requestDrain
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	handler := drain.wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	}))
	srv := httptest.NewServer(handler)
	defer srv.CloseClientConnections()
	bound, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(bound, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	disconnected := make(chan error, 1)
	go func() {
		res, err := srv.Client().Do(req)
		if res != nil {
			res.Body.Close()
		}
		disconnected <- err
	}()
	select {
	case <-entered:
	case <-bound.Done():
		t.Fatal("no request")
	}
	expired, expire := context.WithCancel(bound)
	expire()
	done := make(chan error, 1)
	go func() { done <- drain.shutdown(expired, srv.Config) }()
	select {
	case err := <-disconnected:
		if err == nil {
			t.Fatal("expected transport disconnect")
		}
	case <-bound.Done():
		t.Fatal("socket stayed open")
	}
	select {
	case <-done:
		t.Fatal("shutdown returned before handler")
	default:
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("new admission: %d", rec.Code)
	}
	close(release)
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("unexpected shutdown result: %v", err)
		}
	case <-bound.Done():
		t.Fatal("handler did not drain")
	}
	srv.Close()
}
