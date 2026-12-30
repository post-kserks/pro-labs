package executor

import "testing"

func TestPF29LazyCaches(t *testing.T) {
	s := NewSessionWithConfig(SessionConfig{LazyCaches: true})
	defer s.Close()
	if s.planCache != nil || s.resultCache != nil {
		t.Fatal("eager allocation")
	}
	s.InvalidatePlanCache("x")
	s.InvalidateResultCache("x")
	if s.planCache != nil || s.resultCache != nil {
		t.Fatal("invalidating absent caches allocated them")
	}
	p, r := s.GetPlanCache(), s.GetResultCache()
	if p == nil || r == nil || p != s.GetPlanCache() || r != s.GetResultCache() {
		t.Fatal("cache getters not stable")
	}
	other := NewSessionWithConfig(SessionConfig{LazyCaches: true})
	defer other.Close()
	if p == other.GetPlanCache() || r == other.GetResultCache() {
		t.Fatal("cache shared between sessions")
	}
}
