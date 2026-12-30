package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"

	"vaultdb/internal/testutil"
)

// Cancellation after the WAL decision entered Sync must keep the lease
// until the outcome is known, even if the client can no longer read it.
func TestHTTPLeaseDisconnectDuringCommit(t *testing.T) {
	for _, path := range []string{"/api/query", "/api/query/stream"} {
		for _, explicit := range []bool{false, true} {
			for _, fail := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/explicit=%t/failure=%t", path, explicit, fail), func(t *testing.T) {
					testHTTPLeaseDisconnectDuringCommit(t, path, explicit, fail)
				})
			}
		}
	}
}

func testHTTPLeaseDisconnectDuringCommit(t *testing.T, path string, explicit, fail bool) {
	t.Helper()
	dir := t.TempDir()
	store, manager, journal, file, closeStore := testutil.OpenCommitTestDatabaseAt(t, dir)
	srv := New(Config{Storage: store, TxManager: manager, WAL: journal, Auth: mustAuth(t, false, nil), SessionPoolMaxOpen: 1, SessionPoolMaxIdle: 1})
	t.Cleanup(srv.sessionPool.Close)
	t.Cleanup(srv.sessions.stop)
	mux := srv.apiMux()
	query := func(sql, id string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"database":"testdb","query":%q,"session_id":%q}`, sql, id)
		req := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	setup := func(sql, id string) *httptest.ResponseRecorder {
		t.Helper()
		rec := query(sql, id)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", sql, rec.Code, rec.Body)
		}
		return rec
	}
	setup("CREATE TABLE items (id INT PRIMARY KEY)", "")
	id := ""
	sql := "INSERT INTO items VALUES (1)"
	if explicit {
		var begin struct {
			ID string `json:"session_id"`
		}
		if err := json.Unmarshal(setup("BEGIN", "").Body.Bytes(), &begin); err != nil || begin.ID == "" {
			t.Fatalf("BEGIN: %v", err)
		}
		id = begin.ID
		setup(sql, id)
		sql = "COMMIT"
	}
	var syncErr error
	if fail {
		syncErr = errors.New("injected WAL sync failure")
	}
	entered, release := file.BlockNextSync(syncErr)
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handlerDone := make(chan struct{})
	network := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(network.Close)
	firstByte := make(chan struct{}, 1)
	requestCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotFirstResponseByte: func() { firstByte <- struct{}{} },
	})
	body := fmt.Sprintf(`{"database":"testdb","query":%q,"session_id":%q}`, sql, id)
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, network.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	clientDone := make(chan error, 1)
	go func() {
		resp, err := network.Client().Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		clientDone <- err
	}()
	select {
	case <-entered:
	case <-firstByte:
		t.Fatal("HTTP sent a response before WAL Sync")
	case err := <-clientDone:
		t.Fatalf("HTTP client returned before WAL Sync: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("commit did not reach WAL Sync")
	}
	cancel()
	select {
	case err := <-clientDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected the client to disconnect: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("client did not disconnect while Sync blocked")
	}
	select {
	case <-firstByte:
		t.Fatal("HTTP sent response bytes before disconnect and WAL Sync")
	default:
	}
	if got := srv.sessionPool.Stats(); got.Active != 1 {
		t.Fatalf("lease released before decision: %+v", got)
	}
	select {
	case <-handlerDone:
		t.Fatal("handler finished before Sync")
	default:
	}
	release()
	select {
	case <-handlerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("commit did not finish")
	}
	if got := srv.sessionPool.Stats(); got.Active != 0 || got.Idle != 1 {
		t.Fatalf("lease not released: %+v", got)
	}
	if fail {
		rejected := query("INSERT INTO items VALUES (2)", "")
		if rejected.Code < 400 || !strings.Contains(rejected.Body.String(), "commit outcome unknown") || !strings.Contains(rejected.Body.String(), syncErr.Error()) {
			t.Fatalf("write after lost response and failed Sync: HTTP %d %s", rejected.Code, rejected.Body)
		}
	} else if n := leaseRows(t, "/api/query", setup("SELECT id FROM items", "")); n != 1 {
		t.Fatalf("expected one durable row, got %d", n)
	}
	testutil.RequireCommitWALRecords(t, journal, 0, true)
	srv.sessions.stop()
	srv.sessionPool.Close()
	if err := closeStore(); err != nil {
		t.Fatal(err)
	}

	// The one-shot Sync error leaves a decision that Close subsequently syncs.
	for attempt := 1; attempt <= 2; attempt++ {
		t.Run(fmt.Sprintf("reopen_%d", attempt), func(t *testing.T) {
			store, manager, journal := testutil.ReopenCommitTestDatabase(t, dir)
			reopened := New(Config{Storage: store, TxManager: manager, WAL: journal, Auth: mustAuth(t, false, nil)})
			t.Cleanup(reopened.sessionPool.Close)
			t.Cleanup(reopened.sessions.stop)
			for _, sql := range []string{"SELECT id FROM items", "SELECT id FROM items WHERE id = 1"} {
				rec := leaseRequest(reopened, context.Background(), "/api/query", sql)
				var result struct {
					Rows [][]any `json:"rows"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != http.StatusOK || fmt.Sprint(result.Rows) != "[[1]]" {
					t.Fatalf("%s after reopen %d: HTTP %d %s, parse error %v", sql, attempt, rec.Code, rec.Body, err)
				}
			}
		})
	}
}
