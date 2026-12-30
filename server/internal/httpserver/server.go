package httpserver

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"vaultdb/internal/auth"
	"vaultdb/internal/config"
	"vaultdb/internal/core/ai"
	"vaultdb/internal/core/audit"
	"vaultdb/internal/core/executor"
	"vaultdb/internal/core/metrics"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
	"vaultdb/internal/core/wal"
	"vaultdb/internal/pool"
)

type Config struct {
	WAL                       *wal.WAL
	Host                      string
	Port                      int
	MonitorPort               int
	ShutdownTimeout           time.Duration
	Version                   string
	MaxRequestSizeBytes       int
	MaxRows                   int
	QueryTimeoutSec           int
	MaxPreparedStmts          int
	ResultCacheSize           int
	ResultCacheTTLSec         int
	AllowedOrigins            []string
	Storage                   storage.StorageEngine
	Auth                      *auth.Manager
	Logger                    *slog.Logger
	Metrics                   *metrics.Collector
	TxManager                 *txmanager.Manager
	ActiveConnections         func() int64
	Broadcaster               *executor.Broadcaster
	Embedder                  ai.Embedder
	RateLimiter               *RateLimiter
	TLSCertFile               string
	TLSKeyFile                string
	TLSMinVersion             string // "1.2" or "1.3"
	TLSEnforce                bool
	TLSRedirectHTTP           bool
	AuthRequireTLSForToken    bool
	MaxLiveQuerySubscriptions int
	MaxLiveQueryDurationSec   int
	SessionPoolMaxIdle        int
	SessionPoolMaxOpen        int
	SessionPoolIdleTimeoutSec int
	AuditTable                *audit.TableLog
	AuditVerifyInterval       time.Duration
}

type Server struct {
	cfg                 Config
	startedAt           time.Time
	metrics             *metrics.Collector
	txm                 *txmanager.Manager
	br                  *executor.Broadcaster
	activeSubscriptions atomic.Int64
	sessions            *sessionStore
	sessionPool         *pool.SessionPool
	ownsAuth            bool // auth manager was created by New and must be closed by Start
}

// sessionStore manages HTTP transaction sessions keyed by session ID.
type sessionStore struct {
	stopped  bool
	mu       sync.Mutex
	sessions map[string]*httpSessionEntry
	stopOnce sync.Once
	stopCh   chan struct{}
}

type httpSessionEntry struct {
	busy    bool // protected by sessionStore.mu
	release func(*executor.Session)

	session    *executor.Session
	database   string
	lastAccess time.Time
}

const sessionIdleTimeout = 5 * time.Minute

func newSessionStore() *sessionStore {
	ss := &sessionStore{
		sessions: make(map[string]*httpSessionEntry),
		stopCh:   make(chan struct{}),
	}
	go ss.cleanupLoop()
	return ss
}

func (ss *sessionStore) cleanupLoop() {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ss.stopCh:
			return
		case <-ticker.C:
			ss.cleanup()
		}
	}
}

func (ss *sessionStore) cleanup() {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	now := time.Now()
	for id, entry := range ss.sessions {
		if !entry.busy && now.Sub(entry.lastAccess) > sessionIdleTimeout {
			entry.close()
			delete(ss.sessions, id)
		}
	}
}

func (ss *sessionStore) get(id string) *httpSessionEntry {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	entry, ok := ss.sessions[id]
	if !ok {
		return nil
	}
	entry.lastAccess = time.Now()
	return entry
}

func (entry *httpSessionEntry) close() {
	if entry.release != nil {
		entry.session.Reset()
		entry.release(entry.session)
	} else {
		entry.session.Close()
	}
}

// lease prevents a concurrent statement or the sweeper from recycling an
// HTTP transaction while it is in use. A terminal statement removes it.
func (ss *sessionStore) lease(id, token string) (*httpSessionEntry, func()) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	entry := ss.sessions[id]
	// Authentication already validated the request. Match the exact bearer
	// before changing busy state, idle deadline, database, or session identity.
	if ss.stopped || entry == nil || entry.busy || entry.session.GetToken() != token {
		return nil, nil
	}
	entry.busy = true
	return entry, func() {
		ss.mu.Lock()
		defer ss.mu.Unlock()
		entry.busy = false
		if ss.stopped && ss.sessions[id] == entry {
			delete(ss.sessions, id)
			entry.close()
			return
		}
		entry.lastAccess = time.Now()
	}
}

func (ss *sessionStore) put(id string, entry *httpSessionEntry) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.stopped {
		entry.close()
		return
	}
	ss.sessions[id] = entry
}

func (ss *sessionStore) remove(id string) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	entry, ok := ss.sessions[id]
	if ok {
		entry.close()
		delete(ss.sessions, id)
	}
}

func (ss *sessionStore) stop() {
	ss.stopOnce.Do(func() {
		close(ss.stopCh)
		ss.mu.Lock()
		defer ss.mu.Unlock()
		ss.stopped = true
		for id, entry := range ss.sessions {
			if entry.busy {
				continue // the owner will release its session when the request ends
			}
			entry.close()
			delete(ss.sessions, id)
		}
	})
}

func New(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	ownsAuth := false
	if cfg.Auth == nil {
		ownsAuth = true
		mgr, err := auth.NewWithCollector(false, nil, cfg.Logger, 60, 10, 300, cfg.Metrics)
		if err != nil {
			cfg.Logger.Error("failed to create auth manager", "error", err)
			cfg.Logger.Warn("continuing with auth disabled")
			mgr, _ = auth.NewDisabled()
		}
		cfg.Auth = mgr
	}
	// A caller-supplied manager keeps its configured localhost bypass; a manager
	// created above already carries the default from auth.NewWithCollector.
	if cfg.Storage != nil {
		cfg.Auth.SetDataDir(cfg.Storage.DataDir())
	}
	if cfg.AuditTable != nil {
		cfg.Auth.SetAuditFunc(func(actor, action, target, detail string) {
			cfg.AuditTable.Append(audit.Entry{
				Actor:  actor,
				Action: action,
				Target: target,
				Detail: detail,
			})
		})
	}
	if cfg.ActiveConnections == nil {
		cfg.ActiveConnections = func() int64 { return 0 }
	}
	if cfg.MaxRequestSizeBytes == 0 {
		cfg.MaxRequestSizeBytes = config.DefaultMaxRequestSize
	}
	if cfg.MaxLiveQuerySubscriptions == 0 {
		cfg.MaxLiveQuerySubscriptions = DefaultMaxLiveQuerySubscriptions
	}
	m := cfg.Metrics
	if m == nil {
		m = metrics.New()
	}
	txm := cfg.TxManager
	if txm == nil {
		txm = txmanager.NewManager()
	}
	br := cfg.Broadcaster
	if br == nil {
		br = executor.NewBroadcaster()
	}
	cfg.TxManager, cfg.Metrics, cfg.Broadcaster = txm, m, br
	return &Server{
		cfg:       cfg,
		startedAt: time.Now().UTC(),
		metrics:   m,
		txm:       txm,
		br:        br,
		sessions:  newSessionStore(),
		ownsAuth:  ownsAuth,
		sessionPool: pool.NewSessionPool(
			func() *executor.Session {
				return newSessionWithConfig(cfg)
			},
			cfg.SessionPoolMaxIdle,
			cfg.SessionPoolMaxOpen,
			time.Duration(cfg.SessionPoolIdleTimeoutSec)*time.Second,
		),
	}
}

// requestDrain joins handlers even if Shutdown times out and Close
// interrupts their sockets. A WAL Sync may still be in flight at that point.
type requestDrain struct {
	mu       sync.Mutex
	stopping bool
	active   sync.WaitGroup
}

func (d *requestDrain) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		if d.stopping {
			d.mu.Unlock()
			http.Error(w, "server stopping", http.StatusServiceUnavailable)
			return
		}
		d.active.Add(1)
		d.mu.Unlock()
		defer d.active.Done()
		next.ServeHTTP(w, r)
	})
}

func (d *requestDrain) shutdown(ctx context.Context, servers ...*http.Server) error {
	d.mu.Lock()
	d.stopping = true
	d.mu.Unlock()
	var first error
	for _, srv := range servers {
		if err := srv.Shutdown(ctx); err != nil {
			if first == nil {
				first = err
			}
			_ = srv.Close()
		}
	}
	d.active.Wait()
	return first
}

func (s *Server) Start(ctx context.Context) error {
	defer func() {
		s.sessions.stop()
		s.sessionPool.Close()
		if s.ownsAuth {
			s.cfg.Auth.Close()
		}
	}()
	var drain requestDrain
	if (s.cfg.TLSCertFile == "") != (s.cfg.TLSKeyFile == "") {
		return fmt.Errorf("TLS requires both certificate and private key")
	}
	tlsEnabled := s.cfg.TLSCertFile != "" && s.cfg.TLSKeyFile != ""

	if s.cfg.TLSEnforce && !tlsEnabled {
		return fmt.Errorf("TLS enforcement is enabled but TLS is not configured (cert_file=%q, key_file=%q)", s.cfg.TLSCertFile, s.cfg.TLSKeyFile)
	}

	if !tlsEnabled {
		s.cfg.Logger.Warn("SECURITY WARNING: TLS is disabled — auth tokens are transmitted in plaintext. Enable TLS (tls.cert_file + tls.key_file) in production.")
		if s.cfg.AuthRequireTLSForToken {
			s.cfg.Logger.Warn("auth.require_tls_for_token is enabled — requests with auth tokens will be rejected when TLS is not active")
		}
	}

	// Start audit chain verifier if configured.
	if s.cfg.AuditTable != nil && s.cfg.AuditVerifyInterval > 0 {
		s.cfg.AuditTable.StartVerifier(s.cfg.AuditVerifyInterval, s.cfg.Logger)
		defer s.cfg.AuditTable.StopVerifier()
	}

	apiServer := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", s.cfg.Host, s.cfg.Port),
		Handler:           drain.wrap(s.corsMiddleware(s.apiMux())),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	monitorServer := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", s.cfg.Host, s.cfg.MonitorPort),
		Handler:           drain.wrap(s.monitorMux()),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	if s.cfg.TLSCertFile != "" && s.cfg.TLSKeyFile != "" {
		minVer := uint16(tls.VersionTLS12)
		if s.cfg.TLSMinVersion == "1.3" {
			minVer = tls.VersionTLS13
		}
		tlsCfg := &tls.Config{
			MinVersion: minVer,
			CipherSuites: []uint16{
				tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
				tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
				tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
				tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			},
		}
		apiServer.TLSConfig = tlsCfg
		monitorServer.TLSConfig = tlsCfg.Clone()
	}

	errCh := make(chan error, 2)

	go func() {
		var err error
		if s.cfg.TLSCertFile != "" && s.cfg.TLSKeyFile != "" {
			err = apiServer.ListenAndServeTLS(s.cfg.TLSCertFile, s.cfg.TLSKeyFile)
		} else {
			err = apiServer.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	go func() {
		var err error
		if s.cfg.TLSCertFile != "" && s.cfg.TLSKeyFile != "" {
			err = monitorServer.ListenAndServeTLS(s.cfg.TLSCertFile, s.cfg.TLSKeyFile)
		} else {
			err = monitorServer.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errCh:
	}
	timeout := s.cfg.ShutdownTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	shutdownErr := drain.shutdown(shutdownCtx, apiServer, monitorServer)
	if serveErr != nil {
		return serveErr
	}
	return shutdownErr
}

func (s *Server) apiMux() http.Handler {
	mux := http.NewServeMux()

	// POST endpoints that decode a JSON body require Content-Type: application/json
	// (withJSONBody) so cross-site "simple requests" cannot reach them.
	mux.HandleFunc("/api/query", s.withRateLimit(s.withMethod(http.MethodPost, s.cfg.Auth.Middleware(withJSONBody(s.handleQuery)))))
	mux.HandleFunc("/api/query/stream", s.withRateLimit(s.withMethod(http.MethodPost, s.cfg.Auth.Middleware(withJSONBody(s.handleQueryStream)))))
	mux.HandleFunc("/api/transaction", s.withRateLimit(s.withMethod(http.MethodPost, s.cfg.Auth.Middleware(withJSONBody(s.handleTransaction)))))
	mux.HandleFunc("/api/batch", s.withRateLimit(s.withMethod(http.MethodPost, s.cfg.Auth.Middleware(withJSONBody(s.handleBatch)))))
	mux.HandleFunc("/api/live", s.withRateLimit(s.withSameOrigin(s.cfg.Auth.Middleware(s.handleLiveQuery))))
	mux.HandleFunc("/api/docs/openapi.json", s.withRateLimit(s.withMethod(http.MethodGet, s.cfg.Auth.Middleware(s.handleOpenAPI))))
	mux.HandleFunc("/api/databases", s.withRateLimit(s.withMethod(http.MethodGet, s.cfg.Auth.Middleware(s.handleListDatabases))))
	mux.HandleFunc("/api/databases/", s.withRateLimit(s.cfg.Auth.Middleware(s.handleDatabasesSubroutes)))
	mux.HandleFunc("/api/v2/handshake", s.withRateLimit(s.withMethod(http.MethodPost, s.cfg.Auth.Middleware(withJSONBody(s.handleHandshake)))))

	mux.HandleFunc("/health", s.withMethod(http.MethodGet, s.handleHealth))
	mux.HandleFunc("/ready", s.withMethod(http.MethodGet, s.handleReady))
	mux.HandleFunc("/metrics", s.withRateLimit(s.withMethod(http.MethodGet, s.cfg.Auth.Middleware(s.handleMetrics))))
	mux.HandleFunc("/dashboard", s.withMethod(http.MethodGet, s.cfg.Auth.Middleware(s.handleDashboard)))
	mux.HandleFunc("/admin/security-status", s.withMethod(http.MethodGet, s.cfg.Auth.AdminMiddleware(s.handleSecurityStatus)))
	mux.HandleFunc("/admin/revoke-token", s.withMethod(http.MethodPost, withJSONBody(s.cfg.Auth.AdminMiddleware(s.handleRevokeToken))))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" || r.URL.Path == "/ready" || r.URL.Path == "/metrics" {
			return
		}
		http.NotFound(w, r)
	})

	return withPanicRecovery(s.withHTTPRedirect(s.withRequireTLSForToken(s.withTLSEnforcement(mux))))
}

func (s *Server) monitorMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.withMethod(http.MethodGet, s.handleMonitorHealth))
	mux.HandleFunc("/ready", s.withMethod(http.MethodGet, s.handleReady))
	if s.cfg.Auth.Enabled() {
		mux.HandleFunc("/metrics", s.withRateLimit(s.withMethod(http.MethodGet, s.cfg.Auth.Middleware(s.handleMetrics))))
	} else {
		mux.HandleFunc("/metrics", s.withRateLimit(s.withMethod(http.MethodGet, s.handleMetrics)))
	}
	return withPanicRecovery(s.withHTTPRedirect(s.withRequireTLSForToken(s.withTLSEnforcement(mux))))
}
