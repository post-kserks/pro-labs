package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"

	"vaultdb/internal/testutil"
)

func TestHTTPCommitSync(t *testing.T) {
	for _, path := range []string{"/api/query", "/api/query/stream"} {
		for _, explicit := range []bool{false, true} {
			for _, fail := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/explicit=%t/failure=%t", path[1:], explicit, fail), func(t *testing.T) {
					testHTTPCommitSync(t, path, explicit, fail)
				})
			}
		}
	}
}

func testHTTPCommitSync(t *testing.T, path string, explicit, fail bool) {
	t.Helper()
	store, manager, journal, file := testutil.OpenCommitTestDatabase(t)
	srv := New(Config{Storage: store, TxManager: manager, WAL: journal, Auth: mustAuth(t, false, nil), SessionPoolMaxOpen: 1})
	t.Cleanup(srv.sessionPool.Close)
	t.Cleanup(srv.sessions.stop)
	server := httptest.NewServer(srv.apiMux())
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type response struct {
		code int
		body []byte
		err  error
	}
	query := func(ctx context.Context, path, sql, id string) response {
		body := fmt.Sprintf(`{"database":"testdb","query":%q,"session_id":%q}`, sql, id)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, strings.NewReader(body))
		if err != nil {
			return response{err: err}
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := server.Client().Do(req)
		if err != nil {
			return response{err: err}
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		return response{code: resp.StatusCode, body: data, err: err}
	}
	setup := func(sql, id string) []byte {
		t.Helper()
		result := query(ctx, "/api/query", sql, id)
		if result.err != nil || result.code != http.StatusOK {
			t.Fatalf("%s: HTTP %d %s, error %v", sql, result.code, result.body, result.err)
		}
		return result.body
	}

	setup("CREATE TABLE items (id INT PRIMARY KEY)", "")
	sql, id := "INSERT INTO items VALUES (1)", ""
	if explicit {
		var begin struct {
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(setup("BEGIN", ""), &begin); err != nil || begin.SessionID == "" {
			t.Fatalf("BEGIN: session_id %q, error %v", begin.SessionID, err)
		}
		id = begin.SessionID
		setup(sql, id)
		sql = "COMMIT"
	}

	var syncErr error
	if fail {
		syncErr = errors.New("injected WAL sync failure")
	}
	entered, release := file.BlockNextSync(syncErr)
	defer release()

	// Observe headers as soon as the first byte arrives, even if the body
	// stays open while the handler waits for WAL.
	firstByte := make(chan struct{}, 1)
	requestCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotFirstResponseByte: func() { firstByte <- struct{}{} },
	})
	done := make(chan response, 1)
	go func() { done <- query(requestCtx, path, sql, id) }()

	select {
	case <-entered:
	case <-firstByte:
		t.Fatal("HTTP sent a response before WAL Sync")
	case result := <-done:
		t.Fatalf("request finished before WAL Sync: %+v", result)
	case <-ctx.Done():
		t.Fatal("request did not reach WAL Sync")
	}
	select {
	case <-firstByte:
		t.Fatal("HTTP sent a response while WAL Sync was blocked")
	case result := <-done:
		t.Fatalf("request finished while WAL Sync was blocked: %+v", result)
	case <-time.After(100 * time.Millisecond):
	}
	release()

	var result response
	select {
	case result = <-done:
	case <-ctx.Done():
		t.Fatal("no HTTP response after WAL Sync finished")
	}
	if result.err != nil {
		t.Fatalf("HTTP client: %v", result.err)
	}
	if fail {
		var payload struct {
			Status    string `json:"status"`
			ErrorCode int    `json:"error_code"`
			Message   string `json:"message"`
		}
		err := json.Unmarshal(result.body, &payload)
		if err != nil || result.code < 400 || payload.Status != "error" || payload.ErrorCode != errCodeStorageError ||
			!strings.Contains(payload.Message, "commit outcome unknown") || !strings.Contains(payload.Message, syncErr.Error()) {
			t.Fatalf("expected a storage error with an unknown commit outcome, got HTTP %d %s", result.code, result.body)
		}
		return
	}
	if result.code != http.StatusOK {
		t.Fatalf("expected success, got HTTP %d %s", result.code, result.body)
	}
	if path == "/api/query/stream" {
		if !strings.Contains(string(result.body), "event: done\n") {
			t.Fatalf("missing SSE completion: %s", result.body)
		}
	} else {
		var payload struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(result.body, &payload); err != nil || payload.Status != "ok" {
			t.Fatalf("missing query success: %s", result.body)
		}
	}
	if n := journal.UnsyncedRecords(); n != 0 {
		t.Fatalf("HTTP acknowledged %d pending WAL records", n)
	}
}
