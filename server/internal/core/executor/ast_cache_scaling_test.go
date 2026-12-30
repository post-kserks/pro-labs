package executor

import (
	"fmt"
	"testing"
	"vaultdb/internal/core/parser"
)

func BenchmarkASTCacheScaling(b *testing.B) {
	for _, n := range []int{1, 1000, 10000} {
		keys := make([]string, n)
		stmt := &parser.SelectStatement{TableName: "t"}
		for i := range keys {
			keys[i] = fmt.Sprintf("SELECT * FROM t WHERE id = %d", i)
		}
		b.Run(fmt.Sprintf("parallel_%d", n), func(b *testing.B) {
			c := NewASTCache(n)
			for _, k := range keys {
				c.Put(k, stmt)
			}
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				i := 0
				for pb.Next() {
					if c.Get(keys[i%n]) == nil {
						b.Error("cache miss")
					}
					i++
				}
			})
		})
	}
}

func TestASTCacheTextBudget(t *testing.T) {
	c := NewASTCache(10)
	c.textBudget = 10
	stmt := &parser.SelectStatement{TableName: "t"}
	c.Put("aaaaa", stmt)
	c.Put("bbbbb", stmt)
	if c.Get("aaaaa") == nil {
		t.Fatal("expected hit")
	}
	c.Put("ccccc", stmt)
	if c.Get("bbbbb") != nil || c.Get("aaaaa") == nil || c.Get("ccccc") == nil {
		t.Fatal("incorrect eviction")
	}
	c.Put("12345678901", stmt)
	if c.Get("12345678901") != nil || c.textBytes != 10 || c.lru.Len() != 2 {
		t.Fatal("oversize SQL affected cache")
	}
	c.Put("aaaaa", stmt)
	if c.textBytes != 10 || c.lru.Len() != 2 {
		t.Fatal("replacement changed accounting")
	}
}
