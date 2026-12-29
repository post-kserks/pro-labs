package pool

import (
	"os"
	"sync"
	"testing"
	"time"

	"vaultdb/internal/core/executor"
)

// The first fresh entry must not be revisited indefinitely. Keep the fixture
// independent of wall-clock expiration and never drain it to finish a sweep.
func TestPerformanceAuditSessionSweeperSpin(t *testing.T) {
	for _, tc := range []struct {
		name         string
		fresh, stale int
	}{
		{"empty", 0, 0}, {"one", 1, 0}, {"full", 4, 0}, {"mixed", 2, 2}, {"expired", 0, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewSessionPool(newMockSessionFactory(), 4, 4, time.Hour)
			defer p.Close()
			var entries []*executor.Session
			for i := 0; i < tc.fresh+tc.stale; i++ {
				s := p.factory()
				entries = append(entries, s)
				used := time.Now()
				if i >= tc.fresh {
					used = used.Add(-2 * time.Hour)
				}
				p.sessions <- &sessionEntry{session: s, lastUsed: used}
			}
			done := make(chan struct{})
			go func() { p.cleanIdleSessions(); close(done) }()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("cleanup failed to return while fresh sessions were idle")
			}
			if got := p.Stats(); got.Active != 0 || got.Idle != tc.fresh {
				t.Fatalf("after sweep: %+v", got)
			}
			// Keep the opt-in CPU profile comparable to the original 1 s spin
			// without adding a sleep to ordinary correctness runs.
			if tc.name == "mixed" && os.Getenv("AUDIT_N") != "" {
				time.Sleep(time.Second)
			}
			live := executor.GlobalRegistry.GetActiveSessions()
			for i, s := range entries {
				registered := false
				for _, info := range live {
					if info.ID == s.ID() {
						registered = true
						break
					}
				}
				if registered != (i < tc.fresh) {
					t.Fatalf("session %d registered=%v", i, registered)
				}
			}
			for _, want := range entries[:tc.fresh] {
				got, err := p.Get()
				if err != nil || got != want {
					t.Fatalf("idle order changed or lease failed: %v", err)
				}
				p.Put(got)
			}
		})
	}
}

func TestSessionPoolSweepDuringClose(t *testing.T) {
	p := NewSessionPool(newMockSessionFactory(), 4, 8, time.Minute)
	held, err := p.Get()
	if err != nil {
		t.Fatal(err)
	}
	spare, err := p.Get()
	if err != nil {
		t.Fatal(err)
	}
	p.Put(spare)
	start := make(chan struct{})
	// Register the manual sweep like the production cleanup worker, so Close
	// cannot finish draining while it still owns an entry.
	p.wg.Add(1)
	go func() { defer p.wg.Done(); <-start; p.cleanIdleSessions() }()
	var clients sync.WaitGroup
	clients.Add(3)
	go func() { defer clients.Done(); <-start; p.Put(held) }()
	go func() {
		defer clients.Done()
		<-start
		if s, err := p.Get(); err == nil {
			p.Put(s)
		}
	}()
	go func() { defer clients.Done(); <-start; p.Close() }()
	close(start)
	done := make(chan struct{})
	go func() { clients.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close blocked on sweep or lease")
	}
	if got := p.Stats(); got.Active != 0 || got.Idle != 0 {
		t.Fatalf("after Close: %+v", got)
	}
	for _, s := range executor.GlobalRegistry.GetActiveSessions() {
		if s.ID == held.ID() || s.ID == spare.ID() {
			t.Fatalf("session %v leaked after Close", s.ID)
		}
	}
}
