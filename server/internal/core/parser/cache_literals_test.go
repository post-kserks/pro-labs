package parser

import (
	"reflect"
	"testing"
)

func TestStatementCachePreservesCaseSensitiveSQL(t *testing.T) {
	c := NewStatementCache(8)
	for _, sql := range []string{"SELECT 'Secret';", "SELECT 'secret';", "SELECT 'ЖЁЛТЫЙ';", "SELECT 'жёлтый';", "SELECT * FROM CaseSensitive;", "SELECT * FROM casesensitive;"} {
		want, err := Parse(sql)
		if err != nil {
			t.Fatalf("direct parse %q: %v", sql, err)
		}
		got, err := ParseCachedWith(sql, c)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("cached AST differs from direct parse for %q: %#v vs %#v", sql, got, want)
		}
	}
}
