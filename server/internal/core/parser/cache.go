package parser

import (
	"container/list"
	"strings"
	"sync"
)

const defaultStatementCacheCapacity = 256

type cacheEntry struct {
	key  string
	stmt Statement
}

// StatementCache is a thread-safe LRU cache for parsed SQL statements.
type StatementCache struct {
	mu       sync.RWMutex
	capacity int
	cache    map[string]*list.Element
	lru      *list.List
}

// NewStatementCache creates a new StatementCache with the given capacity.
func NewStatementCache(capacity int) *StatementCache {
	if capacity <= 0 {
		capacity = defaultStatementCacheCapacity
	}
	return &StatementCache{
		capacity: capacity,
		cache:    make(map[string]*list.Element, capacity),
		lru:      list.New(),
	}
}

// Get retrieves a cached statement by exact SQL text (ignoring surrounding whitespace).
// Returns the statement and true if found; nil and false otherwise.
// On hit, the entry is moved to the front of the LRU list.
func (c *StatementCache) Get(sql string) (Statement, bool) {
	key := strings.TrimSpace(sql)

	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.cache[key]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*cacheEntry)
	c.lru.MoveToFront(elem)
	return entry.stmt, true
}

// Put inserts a parsed statement into the cache.
// If the cache is full, the least recently used entry is evicted.
func (c *StatementCache) Put(sql string, stmt Statement) {
	key := strings.TrimSpace(sql)

	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.cache[key]; ok {
		entry := elem.Value.(*cacheEntry)
		c.lru.MoveToFront(elem)
		entry.stmt = stmt
		return
	}

	// Evict if at capacity
	for c.lru.Len() >= c.capacity {
		c.evict()
	}

	key = strings.Clone(key)
	entry := &cacheEntry{key: key, stmt: stmt}
	elem := c.lru.PushFront(entry)
	c.cache[key] = elem
}

// evict removes the least recently used entry. Caller must hold c.mu.
func (c *StatementCache) evict() {
	back := c.lru.Back()
	if back == nil {
		return
	}
	entry := c.lru.Remove(back).(*cacheEntry)
	delete(c.cache, entry.key)
}

// Len returns the number of entries in the cache.
func (c *StatementCache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lru.Len()
}

// Clear removes all entries from the cache.
func (c *StatementCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cache = make(map[string]*list.Element, c.capacity)
	c.lru.Init()
}
