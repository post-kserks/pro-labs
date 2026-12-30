package executor

import (
	"container/list"
	"strings"
	"sync"
	"vaultdb/internal/core/parser"
)

const defaultASTCacheSize = 256

// These are limits on retained SQL text, not the complete AST heap size.
const defaultASTCacheTextBudget = 8 << 20
const maxASTCacheQueryBytes = 256 << 10

// ASTCache is a concurrent LRU cache for immutable parsed SQL statements.
// Keys are exact SQL: normalization must not change literals or identifiers.
type ASTCache struct {
	mu         sync.Mutex
	capacity   int
	textBudget int
	textBytes  int
	entries    map[string]*list.Element
	lru        list.List
}

type astEntry struct {
	sql       string
	statement parser.Statement
}

func NewASTCache(capacity int) *ASTCache {
	if capacity <= 0 {
		capacity = defaultASTCacheSize
	}
	return &ASTCache{capacity: capacity, textBudget: defaultASTCacheTextBudget, entries: make(map[string]*list.Element, capacity)}
}

func (c *ASTCache) Get(sql string) parser.Statement {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[sql]
	if !ok {
		return nil
	}
	c.lru.MoveToFront(elem)
	return elem.Value.(*astEntry).statement
}

func (c *ASTCache) Put(sql string, stmt parser.Statement) {
	if stmt == nil || len(sql) > maxASTCacheQueryBytes || len(sql) > c.textBudget {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[sql]; ok {
		elem.Value.(*astEntry).statement = stmt
		c.lru.MoveToFront(elem)
		return
	}
	for c.lru.Len() >= c.capacity || c.textBytes+len(sql) > c.textBudget {
		oldest := c.lru.Back()
		if oldest == nil {
			return
		}
		entry := oldest.Value.(*astEntry)
		delete(c.entries, entry.sql)
		c.textBytes -= len(entry.sql)
		c.lru.Remove(oldest)
	}
	key := strings.Clone(sql)
	c.entries[key] = c.lru.PushFront(&astEntry{sql: key, statement: stmt})
	c.textBytes += len(key)
}
