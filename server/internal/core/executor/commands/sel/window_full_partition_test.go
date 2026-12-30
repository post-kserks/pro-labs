package sel

import (
	"fmt"
	"testing"

	"vaultdb/internal/core/executor/types"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
)

// Count visits at the actual aggregate argument evaluator. No timing claims;
// the old no-ORDER path re-evaluates the argument for the whole partition
// for each output row in addition to pre-evaluation.
func TestPF24FullPartitionVisits(t *testing.T) {
	prev := types.EvalOperandFn
	t.Cleanup(func() { types.EvalOperandFn = prev })
	arg := &parser.ColumnRef{Name: "v"}
	schema := &storage.TableSchema{Columns: []storage.ColumnSchema{{Name: "v", Type: "INT"}}}
	for _, n := range []int{1000, 10000, 100000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			rows := make([]storage.Row, n)
			for i := range rows {
				rows[i] = storage.Row{int64(i % 100)}
			}
			count := 0
			types.EvalOperandFn = func(expr parser.Expression, row storage.Row, schema *storage.TableSchema, ctx *types.ExecutionContext) (interface{}, error) {
				if expr != arg {
					t.Fatalf("unexpected evaluation %v", expr)
				}
				count++
				return row[0], nil
			}
			wf := &parser.WindowFunctionExpr{FuncName: "MAX", Args: []parser.Expression{arg}}
			c := &SelectCommand{}
			got, _, err := c.applyWindowFunctions(rows, schema, []*parser.WindowFunctionExpr{wf}, &types.ExecutionContext{})
			if err != nil {
				t.Fatal(err)
			}
			for i, r := range got {
				if r[1] != int64(99) || r[0] != rows[i][0] {
					t.Fatalf("output row %d: %v", i, r)
				}
			}
			t.Logf("%d rows: %d argument visits", n, count)
			if count != n {
				t.Errorf("want %d visits; got %d", n, count)
			}
		})
	}
}

// Test values directly so nil is distinguishable from the API's empty text.
func TestPF24FullPartitionAggregateTypes(t *testing.T) {
	prev := types.EvalOperandFn
	t.Cleanup(func() { types.EvalOperandFn = prev })
	types.EvalOperandFn = func(_ parser.Expression, row storage.Row, _ *storage.TableSchema, _ *types.ExecutionContext) (interface{}, error) {
		return row[0], nil
	}
	schema := &storage.TableSchema{Columns: []storage.ColumnSchema{{Name: "v", Type: "FLOAT"}}}
	c := &SelectCommand{}
	for _, rows := range [][]storage.Row{{{nil}, {float64(1.23456)}, {float64(2.34567)}}, {{nil}, {nil}}} {
		for _, fr := range []*parser.FrameSpec{nil, {Mode: "ROWS", StartType: "UNBOUNDED PRECEDING", EndType: "UNBOUNDED FOLLOWING"}} {
			allNull := rows[1][0] == nil
			for _, name := range []string{"COUNT", "SUM", "AVG", "MIN", "MAX"} {
				t.Run(fmt.Sprintf("%t/%v/%s", allNull, fr != nil, name), func(t *testing.T) {
					var want interface{}
					if allNull {
						if name == "COUNT" {
							want = int64(0)
						}
					} else {
						switch name {
						case "COUNT":
							want = int64(2)
						case "SUM":
							a, b := rows[1][0].(float64), rows[2][0].(float64)
							want = a + b
						case "AVG":
							a, b := rows[1][0].(float64), rows[2][0].(float64)
							want = (a + b) / 2
						case "MIN":
							want = rows[1][0]
						case "MAX":
							want = rows[2][0]
						}
					}
					wf := &parser.WindowFunctionExpr{FuncName: name, Args: []parser.Expression{&parser.ColumnRef{Name: "v"}}, Over: parser.WindowSpec{Frame: fr}}
					got, _, err := c.applyWindowFunctions(rows, schema, []*parser.WindowFunctionExpr{wf}, &types.ExecutionContext{})
					if err != nil {
						t.Fatal(err)
					}
					for _, r := range got {
						if r[1] != want {
							t.Errorf("%s got %v (%T), want %v (%T)", name, r[1], r[1], want, want)
						}
					}
				})
			}
		}
	}
}
