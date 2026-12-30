package pool

import (
	"context"
	"testing"
	"time"

	"vaultdb/internal/core/executor"
)

func TestLeaseRejectsDuplicateReturn(t *testing.T) {
	p := NewSessionPool(newMockSessionFactory(), 2, 2, time.Minute)
	defer p.Close()
	s, err := p.Get()
	if err != nil {
		t.Fatal(err)
	}
	p.Put(s)
	p.Put(s) // A returned session must not become two concurrently rentable entries.
	if got := p.Stats(); got.Active != 0 || got.Idle != 1 {
		t.Fatalf("duplicate return corrupts accounting: %+v", got)
	}
	a, err := p.Get()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Put(a)
	b, err := p.Get()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Put(b)
	if a == b {
		t.Fatal("two independent leases share a session")
	}
}

func TestLeaseReleasesFailedFactoryReservation(t *testing.T) {
	p := NewSessionPool(func() *executor.Session { return nil }, 1, 1, time.Minute)
	defer p.Close()
	if s, err := p.Get(); err == nil || s != nil {
		t.Fatalf("nil factory result accepted: %v, %v", s, err)
	}
	if p.Stats().Active != 0 {
		t.Fatal("failed creation leaked active reservation")
	}
}

func TestLeaseCloseWhileFactoryPending(t *testing.T) {
	entered := make(chan struct{})
	resume := make(chan struct{})
	p := NewSessionPool(func() *executor.Session {
		close(entered)
		<-resume
		return newMockSessionFactory()()
	}, 1, 1, time.Minute)
	defer p.Close()
	type result struct {
		sess *executor.Session
		err  error
	}
	done := make(chan result, 1)
	go func() { s, err := p.Get(); done <- result{s, err} }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("factory not entered")
	}
	p.Close()
	close(resume)
	select {
	case r := <-done:
		if r.sess != nil {
			p.Put(r.sess)
		}
		if r.err == nil || r.sess != nil {
			t.Fatalf("closed pool published a lease: %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending creation did not exit")
	}
	if got := p.Stats(); got.Active != 0 || got.Idle != 0 {
		t.Fatalf("after close: %+v", got)
	}
}

func TestLeaseClearsRequestStateOnReuse(t *testing.T) {
	p := NewSessionPool(newMockSessionFactory(), 1, 1, time.Minute)
	defer p.Close()
	s, err := p.Get()
	if err != nil {
		t.Fatal(err)
	}
	s.SetUser("previous user")
	s.SetRole("writer")
	s.SetToken("previous token")
	s.SetCurrentDatabase("previous_db")
	s.SetVariable("synchronous_commit", "off")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.SetServerContext(ctx)
	p.Put(s)
	if s.ServerContext().Err() != nil {
		t.Fatal("idle pool retained cancelled context")
	}
	next, err := p.Get()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Put(next)
	if next != s {
		t.Fatal("expected same session")
	}
	if next.User() != "" || next.GetRole() != "" || next.GetToken() != "" || next.CurrentDatabase() != "" ||
		next.GetVariable("synchronous_commit") != "on" || next.ServerContext().Err() != nil || next.IsInTx() {
		t.Fatal("client-specific state leaked into the next lease")
	}
}
