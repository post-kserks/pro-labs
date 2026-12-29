package vaultdb

import (
	"context"
	"sync"

	"vaultdb/internal/core/executor"
	"vaultdb/internal/core/parser"
)

// Tx owns a session until Commit, Rollback or DB.Close. Do not copy it.
// Calls on a single Tx are serialized. A query context applies to that call only.
type Tx struct {
	db      *VaultDB
	mu      sync.Mutex
	session *executor.Session
}

// Begin starts a transaction on dbName. Callers should defer tx.Rollback().
func (db *VaultDB) Begin(dbName string) (*Tx, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	if db.closed {
		return nil, ErrClosed
	}
	s := db.newSession(dbName)
	if _, err := s.Execute(&parser.BeginStatement{}); err != nil {
		s.Close()
		return nil, err
	}
	tx := &Tx{db: db, session: s}
	db.active.Store(tx, struct{}{})
	return tx, nil
}

// Query executes one statement in the transaction's session.
func (tx *Tx) Query(sql string) (*Result, error) {
	return tx.QueryContext(context.Background(), sql)
}

func (tx *Tx) QueryContext(ctx context.Context, sql string) (*Result, error) {
	tx.db.mu.RLock()
	defer tx.db.mu.RUnlock()
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.session == nil {
		return nil, ErrTxDone
	}
	return executeSQL(ctx, tx.session, sql, true)
}

// Commit ends the transaction even if committing fails.
func (tx *Tx) Commit() error { return tx.finish(&parser.CommitStatement{}) }

// Rollback discards all pending changes.
func (tx *Tx) Rollback() error { return tx.finish(&parser.RollbackStatement{}) }

func (tx *Tx) finish(stmt parser.Statement) error {
	tx.db.mu.RLock()
	defer tx.db.mu.RUnlock()
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.session == nil {
		return ErrTxDone
	}
	defer tx.close()
	_, err := tx.session.Execute(stmt)
	return err
}

// Called with either db.mu exclusively or db.mu shared and tx.mu exclusively.
func (tx *Tx) close() {
	tx.session.Close()
	tx.session = nil
	tx.db.active.Delete(tx)
}
