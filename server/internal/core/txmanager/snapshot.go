package txmanager

import (
	"context"
	"fmt"
	"math"
)

type IsolationLevel string

const (
	ReadCommitted  IsolationLevel = "READ COMMITTED"
	RepeatableRead IsolationLevel = "REPEATABLE READ"
	Serializable   IsolationLevel = "SERIALIZABLE"
)

// EnterStatement holds the publication barrier across the SQL statement,
// including its subqueries and any durable commit decision.
func (m *Manager) EnterStatement(ctx context.Context) (func(), error) {
	select {
	case m.publication <- struct{}{}:
		return func() { <-m.publication }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Publish advances the revision while the publication barrier is held.
func (m *Manager) Publish(catalogChanged bool) {
	m.publicationVersion++
	if catalogChanged {
		m.catalogVersion++
	}
}

func (m *Manager) CheckCatalog(tx *Transaction) error {
	if tx.Isolation != "" && tx.Isolation != ReadCommitted && m.catalogVersion != tx.catalogVersion {
		return fmt.Errorf("%w: database schema changed after BEGIN", ErrTxConflict)
	}
	return nil
}

// BeginAt registers the retained engine snapshot under the publication barrier.
func (m *Manager) BeginAt(level IsolationLevel, xid uint64) *Transaction {
	var versions map[string]uint64
	if level != ReadCommitted {
		m.tableVersionsMu.RLock()
		versions = make(map[string]uint64, len(m.tableVersions))
		for key, version := range m.tableVersions {
			versions[key] = version.Load()
		}
		m.tableVersionsMu.RUnlock()
	}
	return m.begin(level, xid, versions)
}

// OldestSnapshotXID protects versions referenced by an active SQL snapshot.
func (m *Manager) OldestSnapshotXID() uint64 {
	m.activeMu.RLock()
	defer m.activeMu.RUnlock()
	horizon := uint64(math.MaxUint64)
	for _, tx := range m.ActiveTxs {
		if tx.Isolation != "" && tx.Isolation != ReadCommitted && tx.SnapshotXID+1 < horizon {
			horizon = tx.SnapshotXID + 1
		}
	}
	return horizon
}
