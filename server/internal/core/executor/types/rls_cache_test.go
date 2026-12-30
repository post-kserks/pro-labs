package types

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
)

func pf26Schema(exprs ...string) *storage.TableSchema {
	s := &storage.TableSchema{RLSEnabled: true, Columns: []storage.ColumnSchema{{Name: "id", Type: "INT"}}}
	for i, expr := range exprs {
		s.Policies = append(s.Policies, storage.RLSPolicy{Name: fmt.Sprintf("p%d", i), Action: "SELECT", ToUser: "public", UsingExpr: expr})
	}
	return s
}

// Exercise the operator boundary with a counting parser and row-dependent
// evaluator. Actual EvalOperand and SQL entry points are separately tested
// in the executor package; no production global instrumentation.
func pf26MockEvaluator(t testing.TB) {
	t.Helper()
	prev := EvalOperandFn
	t.Cleanup(func() { EvalOperandFn = prev })
	EvalOperandFn = func(expr parser.Expression, row storage.Row, _ *storage.TableSchema, _ *ExecutionContext) (interface{}, error) {
		col, ok := expr.(*parser.ColumnRef)
		if !ok {
			return nil, fmt.Errorf("unexpected expr %T", expr)
		}
		switch col.Name {
		case "early":
			return row[0] == int64(1), nil
		case "late":
			return row[0] == int64(2), nil
		case "never":
			return false, nil
		}
		return nil, fmt.Errorf("unexpected column %s", col.Name)
	}
}

func TestPF26LazyParseScaling(t *testing.T) {
	pf26MockEvaluator(t)
	for _, n := range []int{1000, 2000} {
		for _, c := range []struct {
			name string
			row  int64
			want int
		}{
			{"early", 1, 1}, {"late", 2, 3}, {"deny", 3, 3},
		} {
			t.Run(fmt.Sprintf("%s/%d", c.name, n), func(t *testing.T) {
				var count atomic.Int64
				parse := func(s string) (parser.Expression, error) { count.Add(1); return parser.ParseExpression(s) }
				p, err := prepareRLSPredicate(&ExecutionContext{}, "db", "guard", pf26Schema("early", "never", "late"), "SELECT", parse)
				if err != nil {
					t.Fatal(err)
				}
				if count.Load() != 0 {
					t.Fatal("eager parse")
				}
				for range n {
					ok, err := p(storage.Row{c.row})
					if err != nil || ok != (c.row != 3) {
						t.Fatalf("row decision %t %v", ok, err)
					}
				}
				t.Logf("%d rows: %d parser calls", n, count.Load())
				if int(count.Load()) != c.want {
					t.Errorf("want %d parses, got %d", c.want, count.Load())
				}
			})
		}
	}
}

func TestPF26LazyParseOrderAndConcurrentRows(t *testing.T) {
	pf26MockEvaluator(t)
	for _, tail := range []string{"(", ""} {
		s := pf26Schema("early", tail)
		var count atomic.Int64
		parse := func(s string) (parser.Expression, error) { count.Add(1); return parser.ParseExpression(s) }
		p, err := prepareRLSPredicate(&ExecutionContext{}, "db", "guard", s, "SELECT", parse)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := p(storage.Row{int64(1)}); err != nil || !ok {
			t.Fatalf("unreached invalid policy: %t %v", ok, err)
		}
		if ok, err := p(storage.Row{int64(2)}); ok || err == nil || !strings.Contains(err.Error(), "p1") {
			t.Fatalf("reached invalid policy: %t %v", ok, err)
		}
		if ok, err := p(storage.Row{int64(1)}); err != nil || !ok {
			t.Fatalf("later short circuit: %t %v", ok, err)
		}
	}
	var count atomic.Int64
	p, err := prepareRLSPredicate(&ExecutionContext{}, "db", "guard", pf26Schema("early", "late"), "SELECT", func(s string) (parser.Expression, error) { count.Add(1); return parser.ParseExpression(s) })
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			row := int64(i%3 + 1)
			ok, err := p(storage.Row{row})
			if err != nil || ok != (row != 3) {
				t.Errorf("row %d: %t %v", row, ok, err)
			}
		}()
	}
	wg.Wait()
	if count.Load() != 2 {
		t.Errorf("concurrent parses: %d want 2", count.Load())
	}
}

func BenchmarkPF26Predicate(b *testing.B) {
	pf26MockEvaluator(b)
	for _, n := range []int{1000, 2000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			var count atomic.Int64
			parse := func(s string) (parser.Expression, error) { count.Add(1); return parser.ParseExpression(s) }
			row := storage.Row{int64(3)}
			s := pf26Schema("early", "never", "late")
			b.ReportAllocs()
			for b.Loop() {
				p, err := prepareRLSPredicate(&ExecutionContext{}, "db", "guard", s, "SELECT", parse)
				if err != nil {
					b.Fatal(err)
				}
				for range n {
					if ok, err := p(row); err != nil || ok {
						b.Fatalf("decision %t %v", ok, err)
					}
				}
			}
			b.ReportMetric(float64(count.Load())/float64(b.N), "parses/op")
		})
	}
}
