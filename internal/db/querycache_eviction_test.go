package db

import (
	"testing"
	"time"
)

// A full cache drops the entry read least recently, so a key read on every
// request survives a run of fills.
func TestQueryCache_EvictsLeastRecentlyUsed(t *testing.T) {
	c := NewQueryCache(3, time.Minute)
	c.Set("a", []byte("a"))
	c.Set("b", []byte("b"))
	c.Set("c", []byte("c"))
	if _, ok := c.Get("a"); !ok {
		t.Fatal("a missing before the fill")
	}

	c.Set("d", []byte("d"))

	if _, ok := c.Get("a"); !ok {
		t.Error("a was read last and was evicted")
	}
	if _, ok := c.Get("b"); ok {
		t.Error("b was used least recently and survived")
	}
}

// A full cache drops an expired entry before it evicts a live one, wherever
// the expired entry sits in the use order.
func TestQueryCache_PurgesExpiredBeforeEvictingLive(t *testing.T) {
	clk := &fakeClock{t: time.Now()}
	c := NewQueryCache(3, time.Minute)
	c.clock = clk.Now
	c.Set("b", []byte("b"))
	c.Set("c", []byte("c"))
	c.SetWithTTL("short", []byte("s"), time.Second)
	clk.Advance(2 * time.Second)

	c.Set("d", []byte("d"))

	for _, key := range []string{"b", "c", "d"} {
		if _, ok := c.Get(key); !ok {
			t.Errorf("live entry %s was evicted while an expired one was held", key)
		}
	}
	if s := c.Stats().Size; s != 3 {
		t.Errorf("size = %d, want 3", s)
	}
}

// BenchmarkQueryCache_FillAtCapacity fills a full cache while other
// goroutines read it, the shape of a plugin cache under load.
func BenchmarkQueryCache_FillAtCapacity(b *testing.B) {
	const size = 1000
	c := NewQueryCache(size, time.Minute)
	keys := make([]string, size)
	for i := range keys {
		keys[i] = BuildCacheKey("bench", "postgres", "t", "SELECT 1", []any{i})
		c.Set(keys[i], []byte("v"))
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if i%4 == 0 {
				c.Set(BuildCacheKey("bench", "postgres", "t", "SELECT 2", []any{i}), []byte("v"))
			} else {
				c.Get(keys[i%size])
			}
			i++
		}
	})
}

// BenchmarkQueryCache_GetParallel reads warm keys from every goroutine, the
// shape of a plugin cache serving hits.
func BenchmarkQueryCache_GetParallel(b *testing.B) {
	const size = 1000
	c := NewQueryCache(size, time.Minute)
	keys := make([]string, size)
	for i := range keys {
		keys[i] = BuildCacheKey("bench", "postgres", "t", "SELECT 1", []any{i})
		c.Set(keys[i], []byte("v"))
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			c.Get(keys[i%size])
			i++
		}
	})
}
