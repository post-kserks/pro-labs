package parser

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func pf25Chain(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(" AND ")
		}
		b.WriteString("id = ")
		b.WriteString(strconv.Itoa(i))
	}
	return b.String()
}

func pf25Insert(n int) string {
	var b strings.Builder
	b.WriteString("INSERT INTO items (id, name) VALUES\n")
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",\n")
		}
		fmt.Fprintf(&b, "(%d, 'строка-%d')", i, i)
	}
	return b.String()
}

var pf25StringSink string
var pf25StmtSink Statement

func BenchmarkPF25Format(b *testing.B) {
	for _, n := range []int{1, 16, 128, 1024} {
		sql := "SELECT id FROM items WHERE " + pf25Chain(n)
		stmt, err := Parse(sql)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("Chain%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				pf25StringSink = FormatStatement(stmt)
			}
		})
	}
}

func BenchmarkPF25ParseUncached(b *testing.B) {
	for _, v := range []struct{ name, sql string }{{"Short", "SELECT id FROM items WHERE id = 1"}, {"Insert16", pf25Insert(16)}, {"Insert256", pf25Insert(256)}, {"Insert1024", pf25Insert(1024)}} {
		sql := v.sql
		b.Run(v.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				stmt, err := Parse(sql)
				if err != nil {
					b.Fatal(err)
				}
				pf25StmtSink = stmt
			}
		})
	}
}

func TestPF25FormatLongChain(t *testing.T) {
	for _, n := range []int{1, 16, 128, 1024} {
		stmt, err := Parse("SELECT id FROM items WHERE " + pf25Chain(n))
		if err != nil {
			t.Fatal(err)
		}
		var expected strings.Builder
		expected.WriteString("SELECT id FROM items WHERE ")
		expected.WriteString(strings.Repeat("(", n-1))
		expected.WriteString("id = 0")
		for i := 1; i < n; i++ {
			fmt.Fprintf(&expected, " AND id = %d)", i)
		}
		want := expected.String()
		if got := FormatStatement(stmt); got != want {
			t.Fatalf("chain%d: mismatch at output lengths got=%d want=%d", n, len(got), len(want))
		}
		// Repeated reads must not mutate shared AST, including concurrent callers.
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 4; j++ {
					if got := FormatStatement(stmt); got != want {
						t.Error("shared AST mutated")
						return
					}
				}
			}()
		}
		wg.Wait()
	}
}

func TestPF25UnicodeCoordinates(t *testing.T) {
	if _, err := ParseExpression("имя = 'строка'\n  @"); err == nil || !strings.Contains(err.Error(), "line 2, col 3") {
		t.Fatalf("coordinate: %v", err)
	}
	if _, err := ParseExpression("名 = '😀' @"); err == nil || !strings.Contains(err.Error(), "line 1, col 9") {
		t.Fatalf("Unicode coordinate: %v", err)
	}
	stmt, err := Parse("SELECT имя FROM items\nWHERE имя = 'Привет 😀'")
	if err != nil {
		t.Fatal(err)
	}
	if got := FormatStatement(stmt); got != "SELECT имя FROM items WHERE имя = 'Привет 😀'" {
		t.Fatalf("Unicode format: %s", got)
	}
	// Long multiline unique rows are parsed without cache.
	if _, err := Parse(pf25Insert(1024)); err != nil {
		t.Fatal(err)
	}
}

// Compare these output snapshots byte-for-byte between before/after binaries.
func TestPF25FormattingCorpus(t *testing.T) {
	sqls := []string{
		"SELECT DISTINCT t.id AS i, COALESCE(t.qty, 0) AS q FROM items AS t LEFT JOIN users AS u ON t.id = u.id WHERE NOT (t.qty BETWEEN 1 AND 7) AND u.name IN ('Привет', '😀') ORDER BY t.id DESC LIMIT 10 OFFSET 1",
		"SELECT id, SUM(qty) AS total FROM items GROUP BY id HAVING SUM(qty) > 10 ORDER BY id",
		"SELECT x.id FROM (SELECT id FROM items WHERE qty > 2) AS x",
		"SELECT id FROM items LIMIT $1 OFFSET $2",
		"SELECT CASE WHEN qty > 2 THEN 'Yes' ELSE 'No' END AS x FROM items",
		"SELECT ROW_NUMBER() OVER (PARTITION BY id ORDER BY qty DESC) FROM items",
	}
	for _, sql := range sqls {
		stmt, err := Parse(sql)
		if err != nil {
			t.Fatalf("invalid corpus %q: %v", sql, err)
		}
		t.Logf("formatted %q", FormatStatement(stmt))
	}
	// Preserve exact existing representation, including escape-sensitive values;
	// formatter does not claim complete/lossless SQL serialization.
	for _, expr := range []Expression{
		&Value{Type: "string", StrVal: "O'Reilly\\\n😀"},
		&Value{Type: "int", IntVal: -9223372036854775808},
		&Value{Type: "float", FltVal: 1e-100},
		&WindowExpr{Function: "row_number", PartitionBy: []Expression{&ColumnRef{Name: "id"}}, OrderBy: []OrderByClause{{Expr: &ColumnRef{Name: "qty"}, Asc: true}}},
	} {
		t.Logf("formatted %q", FormatExpression(expr))
	}
}
