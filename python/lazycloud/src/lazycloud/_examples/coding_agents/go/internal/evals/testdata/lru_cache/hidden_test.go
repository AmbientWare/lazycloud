package cache

import "testing"

func TestTheLeastRecentlyUsedEntryIsEvicted(t *testing.T) {
	c := New(2)
	c.Put("a", 1)
	c.Put("b", 2)
	c.Get("a")
	c.Put("c", 3)
	expect(t, c, "a", 1)
	expect(t, c, "c", 3)
	if _, ok := c.Get("b"); ok {
		t.Error("b was not evicted")
	}
}

func TestReplacingAValueCountsAsAUse(t *testing.T) {
	c := New(2)
	c.Put("a", 1)
	c.Put("b", 2)
	c.Put("a", 10)
	c.Put("c", 3)
	expect(t, c, "a", 10)
	if _, ok := c.Get("b"); ok {
		t.Error("b was not evicted")
	}
}

func expect(t *testing.T, c *Cache, key string, want int) {
	t.Helper()
	if value, ok := c.Get(key); !ok || value != want {
		t.Errorf("%s: got %d, %t, want %d", key, value, ok, want)
	}
}
