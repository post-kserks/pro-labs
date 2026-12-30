package tx2pc

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

func state(t *testing.T, c *TwoPhaseCoordinator, id string, want TransactionState) {
	t.Helper()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if got, ok := c.transactions[id]; !ok || got != want {
		t.Fatalf("tx %q state=%v exists=%v; want %v", id, got, ok, want)
	}
}

// The current coordinator is an in-memory prototype. These tests enforce only
// its local state-machine invariants; no durable or distributed claim follows.
func TestCoordinatorTerminalStates(t *testing.T) {
	c := NewTwoPhaseCoordinator()
	ctx := context.Background()
	if err := c.Commit(ctx, "unknown"); err == nil {
		t.Fatal("commit of unknown transaction succeeded")
	}
	if err := c.Rollback(ctx, "unknown"); err == nil {
		t.Fatal("rollback of unknown transaction succeeded")
	}
	if err := c.Prepare(ctx, "commit"); err != nil {
		t.Fatal(err)
	}
	state(t, c, "commit", TxStatePrepared)
	if err := c.Commit(ctx, "commit"); err != nil {
		t.Fatal(err)
	}
	state(t, c, "commit", TxStateCommitted)
	if err := c.Rollback(ctx, "commit"); err == nil {
		t.Fatal("committed transaction was rolled back")
	}
	state(t, c, "commit", TxStateCommitted)
	if err := c.Prepare(ctx, "abort"); err != nil {
		t.Fatal(err)
	}
	if err := c.Rollback(ctx, "abort"); err != nil {
		t.Fatal(err)
	}
	state(t, c, "abort", TxStateAborted)
	if err := c.Commit(ctx, "abort"); err == nil {
		t.Fatal("aborted transaction was committed")
	}
	state(t, c, "abort", TxStateAborted)
	state(t, c, "commit", TxStateCommitted)
}

func TestCoordinatorIndependentTransactionsConcurrent(t *testing.T) {
	c := NewTwoPhaseCoordinator()
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("tx-%d", i)
			if err := c.Prepare(ctx, id); err != nil {
				t.Error(err)
				return
			}
			if i%2 == 0 {
				if err := c.Commit(ctx, id); err != nil {
					t.Error(err)
				}
			} else {
				if err := c.Rollback(ctx, id); err != nil {
					t.Error(err)
				}
			}
		}(i)
	}
	wg.Wait()
	for i := 0; i < 64; i++ {
		want := TxStateAborted
		if i%2 == 0 {
			want = TxStateCommitted
		}
		state(t, c, fmt.Sprintf("tx-%d", i), want)
	}
}

func TestCoordinatorConflictingDecisions(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < 64; i++ {
		c := NewTwoPhaseCoordinator()
		if err := c.Prepare(ctx, "tx"); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var commit, abort error
		start := make(chan struct{})
		wg.Add(2)
		go func() { defer wg.Done(); <-start; commit = c.Commit(ctx, "tx") }()
		go func() { defer wg.Done(); <-start; abort = c.Rollback(ctx, "tx") }()
		close(start)
		wg.Wait()
		if (commit == nil) == (abort == nil) {
			t.Fatalf("exactly one conflicting decision must succeed: commit=%v rollback=%v", commit, abort)
		}
		if commit == nil {
			state(t, c, "tx", TxStateCommitted)
		} else {
			state(t, c, "tx", TxStateAborted)
		}
	}
}
