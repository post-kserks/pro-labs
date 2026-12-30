package httpserver

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
)

const (
	errCodeBadRequest       = 3001
	errCodeParseError       = 3002
	errCodeUnknownColumn    = 3003
	errCodeStorageError     = 3004
	errCodeTxUnsupported    = 3005
	errCodeRateLimited      = 3006
	errCodeNotNullViolation = 3007
	errCodeTypeMismatch     = 3008
	errCodeTableNotFound    = 3009
	errCodeDatabaseNotFound = 3010
	errCodeDuplicateValue   = 3011
	errCodeCheckConstraint  = 3012
	errCodeForeignKey       = 3013
	errCodeQueryTimeout     = 3014
	errCodeTLSEnforced      = 4001
	errCodeTokenRequiresTLS = 4002
	errCodeInternal         = 5000
	errCodeNotImplemented   = 9999

	DefaultMaxLiveQuerySubscriptions = 1000
)

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:")

		origin := r.Header.Get("Origin")
		allowed := false
		if origin != "" && len(s.cfg.AllowedOrigins) > 0 {
			for _, o := range s.cfg.AllowedOrigins {
				if o == origin {
					allowed = true
					break
				}
			}
		}
		if allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withRateLimit(next http.HandlerFunc) http.HandlerFunc {
	if s.cfg.RateLimiter == nil {
		return next
	}
	return s.cfg.RateLimiter.Middleware(next)
}

func (s *Server) withMethod(method string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		next(w, r)
	}
}

// withJSONBody rejects requests whose Content-Type is not application/json
// (parameters such as charset are allowed) with 415. Browsers can send
// text/plain, form or multipart bodies cross-origin without a CORS preflight —
// which, with localhost bypass, would let any web page run SQL. Requiring JSON
// forces a preflight that corsMiddleware only grants to AllowedOrigins.
func withJSONBody(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isJSONContentType(r.Header.Get("Content-Type")) {
			writeError(w, http.StatusUnsupportedMediaType, errCodeBadRequest, "Content-Type must be application/json")
			return
		}
		next(w, r)
	}
}

// isJSONContentType reports whether ct's media type is application/json.
// It avoids mime.ParseMediaType to keep the per-request path allocation-free.
func isJSONContentType(ct string) bool {
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	return strings.EqualFold(strings.TrimSpace(ct), "application/json")
}

// withSameOrigin rejects browser requests from foreign origins. Requests with no
// Origin header (non-browser clients, same-origin GETs) are allowed, as are
// origins whose host matches the request Host or that appear in AllowedOrigins.
// Used for /api/live, which streams query results over a GET (EventSource or
// WebSocket upgrade) and therefore is not protected by withJSONBody.
func (s *Server) withSameOrigin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.originAllowed(r) {
			writeError(w, http.StatusForbidden, errCodeBadRequest, "cross-origin request rejected")
			return
		}
		next(w, r)
	}
}

func (s *Server) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	for _, o := range s.cfg.AllowedOrigins {
		if o == origin {
			return true
		}
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		// Includes the opaque "null" origin sent by sandboxed frames and file:// pages.
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func writeJSON(w http.ResponseWriter, status int, payload interface{}) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status, code int, message string) {
	writeJSON(w, status, map[string]interface{}{
		"status":     "error",
		"error_code": code,
		"message":    message,
	})
}

func writeStorageError(w http.ResponseWriter, status, code int, err error, logger *slog.Logger) {
	logger.Warn("storage error", "error", err)
	msg := err.Error()
	if len(msg) > 200 {
		msg = msg[:200] + "..."
	}

	// Classify error and use specific error code
	specificCode := classifyError(err)
	if specificCode != 0 {
		code = specificCode
	}

	writeJSON(w, status, map[string]interface{}{
		"status":     "error",
		"error_code": code,
		"message":    msg,
	})
}

func classifyError(err error) int {
	msg := err.Error()

	// NOT NULL constraint violations
	if containsAny(msg, "NOT NULL constraint failed") {
		return errCodeNotNullViolation
	}

	// Type mismatch / conversion errors
	if containsAny(msg, "cannot convert", "cannot parse", "invalid ENUM value") {
		return errCodeTypeMismatch
	}

	// Table not found
	if containsAny(msg, "does not exist") && containsAny(msg, "table") {
		return errCodeTableNotFound
	}

	// Database not found
	if containsAny(msg, "does not exist") && containsAny(msg, "database") {
		return errCodeDatabaseNotFound
	}

	// Duplicate value / unique violations
	if containsAny(msg, "duplicate primary key", "already exists", "UNIQUE constraint") {
		return errCodeDuplicateValue
	}

	// CHECK constraint violations
	if containsAny(msg, "CHECK constraint") {
		return errCodeCheckConstraint
	}

	// FOREIGN KEY violations
	if containsAny(msg, "foreign key constraint") {
		return errCodeForeignKey
	}

	// Query timeout
	if containsAny(msg, "query timeout") {
		return errCodeQueryTimeout
	}

	return 0
}

func containsAny(s string, substrs ...string) bool {
	for _, sub := range substrs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func emptyIfNil(columns []string) []string {
	if columns == nil {
		return []string{}
	}
	return columns
}

func extractHealthToken(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimPrefix(auth, "Bearer ")
	}
	if token := r.Header.Get("X-VaultDB-Token"); token != "" {
		return token
	}
	return ""
}

const dashboardHTML = `<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8">
<title>VaultDB Dashboard</title>
<style>
body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; margin: 20px; background: #f5f5f5; }
h1 { color: #333; }
.metric { background: white; padding: 15px; margin: 10px 0; border-radius: 8px; box-shadow: 0 2px 4px rgba(0,0,0,0.1); }
.metric h3 { margin: 0 0 10px 0; color: #666; }
.value { font-size: 24px; font-weight: bold; color: #2c3e50; }
.refresh { background: #3498db; color: white; border: none; padding: 10px 20px; border-radius: 5px; cursor: pointer; }
.refresh:hover { background: #2980b9; }
</style>
</head>
<body>
<h1>VaultDB Dashboard</h1>
<button class="refresh" onclick="refresh()">Refresh</button>
<div id="metrics">Loading...</div>
<script src="/dashboard.js"></script>
</body>
</html>
`

// withTLSEnforcement rejects non-TLS connections when TLS enforcement is enabled.
func (s *Server) withTLSEnforcement(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.TLSEnforce && r.TLS == nil {
			writeError(w, http.StatusBadRequest, errCodeTLSEnforced, "TLS required: this server requires HTTPS connections. Please use TLS to connect.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// withRequireTLSForToken rejects requests containing auth tokens when TLS is not active.
func (s *Server) withRequireTLSForToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.AuthRequireTLSForToken && r.TLS == nil {
			authHeader := r.Header.Get("Authorization")
			tokenHeader := r.Header.Get("X-VaultDB-Token")
			if authHeader != "" || tokenHeader != "" {
				writeError(w, http.StatusBadRequest, errCodeTokenRequiresTLS, "Auth tokens are not accepted over unencrypted connections. Use HTTPS.")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// withHTTPRedirect automatically redirects HTTP requests to HTTPS when redirect_http is enabled.
func (s *Server) withHTTPRedirect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.TLSRedirectHTTP && r.TLS == nil {
			target := &url.URL{
				Scheme:   "https",
				Host:     r.Host,
				Path:     r.URL.Path,
				RawQuery: r.URL.RawQuery,
			}
			http.Redirect(w, r, target.String(), http.StatusMovedPermanently)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// withPanicRecovery wraps a handler to recover from panics, log the stack trace, and return 500.
func withPanicRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				stack := debug.Stack()
				slog.Error("panic recovered",
					"error", rec,
					"stack", string(stack),
					"method", r.Method,
					"path", r.URL.Path,
				)
				http.Error(w, `{"status":"error","error_code":5000,"message":"internal server error"}`, http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}
