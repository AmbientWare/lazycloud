// Package cache keeps the entries used most recently.
package cache

// Cache holds a bounded number of entries.
type Cache struct{}

// New returns an empty cache for a number of entries.
func New(capacity int) *Cache { panic("not implemented") }

// Get returns the value under a key and whether there is one.
func (c *Cache) Get(key string) (int, bool) { panic("not implemented") }

// Put stores a value under a key.
func (c *Cache) Put(key string, value int) { panic("not implemented") }
