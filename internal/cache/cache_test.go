package cache

import (
	"testing"
	"time"
)

func TestGetSetTTL(t *testing.T) {
	c := New(8)
	c.Set("key", "value", time.Minute)
	if got, ok := c.Get("key"); !ok || got != "value" {
		t.Fatalf("Get = (%v, %v), want (value, true)", got, ok)
	}

	c.Set("expired", "value", time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	if _, ok := c.Get("expired"); ok {
		t.Fatal("expired entry was returned")
	}

	c.Set("ignored", "value", 0)
	if _, ok := c.Get("ignored"); ok {
		t.Fatal("entry with zero TTL should not be stored")
	}
}

func TestEvictionKeepsBound(t *testing.T) {
	c := New(2)
	c.Set("a", 1, time.Minute)
	c.Set("b", 2, time.Minute)
	c.Set("c", 3, time.Minute)
	if c.Len() > 2 {
		t.Fatalf("cache has %d entries, want <= 2", c.Len())
	}
	if _, ok := c.Get("c"); !ok {
		t.Fatal("newest entry was evicted")
	}
}
