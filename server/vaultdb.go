package vaultdb

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"

	"vaultdb/internal/core/ai"
	"vaultdb/internal/core/audit"
	"vaultdb/internal/core/executor"
	"vaultdb/internal/core/metrics"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
	"vaultdb/internal/core/wal"
)

// VaultDB is the high-level embedded database engine.
type VaultDB struct {
	mu      sync.RWMutex // Close waits for in-flight calls, not for idle transactions.
	closed  bool
	active  sync.Map // *Tx -> struct{}, drained on Close
	journal *wal.WAL

	Storage     storage.StorageEngine
	Metrics     *metrics.Collector
	TxManager   *txmanager.Manager
	Broadcaster *executor.Broadcaster
	// Embedder, if set, enables SEMANTIC_MATCH and AI_EMBED.
	Embedder   ai.Embedder
	AuditTable *audit.TableLog
}

// Open creates a new embedded database instance with WAL for durability.
func Open(dataDir string) (*VaultDB, error) {
	walPath := filepath.Join(dataDir, "wal", "vaultdb.wal")
	w, err := wal.Open(walPath)
	if err != nil {
		return nil, fmt.Errorf("open vaultdb WAL: %w", err)
	}

	return openWithWAL(dataDir, w)
}

func openWithWAL(dataDir string, w *wal.WAL) (*VaultDB, error) {
	m := metrics.New()
	txm := txmanager.NewManager()
	s, err := storage.NewPageStorageEngine(dataDir, w, txm)
	if err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("open vaultdb: %w", err)
	}

	if err := s.RecoverFromWAL(); err != nil {
		_ = s.Close()
		_ = w.Close()
		return nil, fmt.Errorf("vaultdb WAL recovery: %w", err)
	}

	// Create audit log system table if not exists.
	auditLog := audit.NewTableLog(s)
	if err := auditLog.EnsureTable(); err != nil {
		slog.Warn("failed to create audit log table", "error", err)
	}

	return &VaultDB{
		journal:     w,
		Storage:     s,
		Metrics:     m,
		TxManager:   txm,
		Broadcaster: executor.NewBroadcaster(),
		AuditTable:  auditLog,
	}, nil
}

var (
	// ErrCommitUnknown means the decision may already be durable. Reopen
	// the database and check the operation's outcome before retrying.
	ErrCommitUnknown = wal.ErrCommitUnknown
	ErrClosed        = errors.New("vaultdb: database is closed")
	ErrTxDone        = errors.New("vaultdb: transaction already finished")
	ErrTxControl     = errors.New("vaultdb: use DB.Begin and Tx.Commit or Tx.Rollback for transaction control")
)

// Close waits for in-flight calls and rolls back any abandoned transactions.
func (db *VaultDB) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return nil
	}
	db.closed = true
	db.active.Range(func(k, v any) bool { k.(*Tx).close(); return true })
	return db.Storage.Close()
}

func (db *VaultDB) newSession(name string) *executor.Session {
	return db.sessionWithCaches(name, false)
}

// newQuerySession defers allocation of caches unused by a one-shot query.
func (db *VaultDB) newQuerySession(name string) *executor.Session {
	return db.sessionWithCaches(name, true)
}

func (db *VaultDB) sessionWithCaches(name string, lazyCaches bool) *executor.Session {
	s := executor.NewSessionWithConfig(executor.SessionConfig{
		Store: db.Storage, Metrics: db.Metrics, TxManager: db.TxManager, Broadcaster: db.Broadcaster,
		Embedder: db.Embedder, WAL: db.journal, LazyCaches: lazyCaches,
	})
	s.AuditTable = db.AuditTable
	if name != "" {
		s.SetCurrentDatabase(name)
	}
	return s
}

// Query executes one statement in a new session. Use Begin for transactions.
func (db *VaultDB) Query(dbName, sql string) (*Result, error) {
	return db.QueryContext(context.Background(), dbName, sql)
}

func (db *VaultDB) QueryContext(ctx context.Context, dbName, sql string) (*Result, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	if db.closed {
		return nil, ErrClosed
	}
	s := db.newQuerySession(dbName)
	defer s.Close()
	return executeSQL(ctx, s, sql, false)
}

func executeSQL(ctx context.Context, s *executor.Session, sql string, inTx bool) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stmt, err := s.Parse(sql)
	if err != nil {
		return nil, err
	}
	switch stmt.(type) {
	case *parser.BeginStatement, *parser.CommitStatement, *parser.RollbackStatement:
		return nil, ErrTxControl
	case *parser.SavepointStatement, *parser.RollbackToSavepointStatement, *parser.ReleaseSavepointStatement:
		if !inTx {
			return nil, ErrTxControl
		}
	}
	s.SetServerContext(ctx)
	defer s.SetServerContext(context.Background())
	r, err := s.Execute(stmt)
	if err != nil {
		return nil, err
	}
	return fromInternal(r), nil
}
