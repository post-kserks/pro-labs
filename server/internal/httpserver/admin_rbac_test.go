package httpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vaultdb/internal/auth"
)

func TestAdminRoutesRequireAuthenticatedAdmin(t *testing.T) {
	for _, addr := range []string{"192.0.2.10:12345", "127.0.0.1:12345", "[::1]:12345"} {
		t.Run(addr, func(t *testing.T) {
			m := mustAuth(t, true, nil)
			t.Cleanup(m.Close)
			m.SetLocalhostBypass(true)
			m.AddToken("admin-token", "admin", "admin")
			m.AddToken("reader-token", "reader", "reader")
			m.AddToken("writer-token", "writer", "writer")
			m.AddToken("victim-token", "victim", "admin")
			srv := newTestServer(t, m)
			mux := srv.apiMux()
			for _, route := range []struct{ method, path, body string }{{http.MethodGet, "/admin/security-status", ""}, {http.MethodPost, "/admin/revoke-token", `{"token":"victim-token"}`}} {
				for _, c := range []struct {
					token string
					want  int
				}{{"", 401}, {"invalid", 401}, {"reader-token", 403}, {"writer-token", 403}, {"admin-token", 200}} {
					req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
					req.RemoteAddr = addr
					req.Header.Set("Content-Type", "application/json")
					if c.token != "" {
						req.Header.Set("Authorization", "Bearer "+c.token)
					}
					rec := httptest.NewRecorder()
					mux.ServeHTTP(rec, req)
					if rec.Code != c.want {
						t.Errorf("%s token %q: status=%d want %d", route.path, c.token, rec.Code, c.want)
					}
					if route.method == http.MethodPost && c.want != 200 && !m.ValidateToken("victim-token") {
						t.Errorf("unauthorized caller %q revoked victim", c.token)
					}
				}
			}
			if m.ValidateToken("victim-token") {
				t.Error("admin could not revoke victim")
			}
		})
	}
}

func TestAdminRevokeDisabledAuth(t *testing.T) {
	m, err := auth.NewDisabled()
	if err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t, m)
	req := httptest.NewRequest(http.MethodPost, "/admin/revoke-token", strings.NewReader(`{"token":"irrelevant"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.apiMux().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("disabled auth revoke: %d want 403", rec.Code)
	}
}
