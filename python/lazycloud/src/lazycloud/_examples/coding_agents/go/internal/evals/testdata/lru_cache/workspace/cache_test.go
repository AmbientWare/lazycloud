package cache

import "testing"

func TestStoredValuesComeBack(t *testing.T) {
	c := New(2)
	c.Put("a", 1)
	if value, ok := c.Get("a"); !ok || value != 1 {
		t.Errorf("a: got %d, %t", value, ok)
	}
	if _, ok := c.Get("b"); ok {
		t.Error("b was never stored")
	}
}
