package cache

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A cache bounded in bytes evicts the least recently used entries until what
// it holds fits, and counts the bytes an entry gives back when it leaves.
func TestMemoryBytes_EvictsByBytes(t *testing.T) {
	ctx := context.Background()
	size := func(v string) int64 { return int64(len(v)) }
	c := NewMemoryBytes[string, string](3*(1000+entryOverhead), 0, size)
	page := strings.Repeat("x", 1000)

	for _, k := range []string{"a", "b", "c"} {
		assert.NoError(t, c.Set(ctx, k, page, 0))
	}
	_, ok := c.Get(ctx, "a")
	assert.True(t, ok, "three pages fit")

	assert.NoError(t, c.Set(ctx, "d", page, 0))
	_, ok = c.Get(ctx, "b")
	assert.False(t, ok, "the least recently used page goes")
	for _, k := range []string{"a", "c", "d"} {
		_, ok = c.Get(ctx, k)
		assert.True(t, ok, k)
	}

	assert.NoError(t, c.Delete(ctx, "a"))
	c.DeleteFunc(ctx, func(k string) bool { return k == "c" })
	assert.NoError(t, c.Set(ctx, "e", page, 0))
	assert.NoError(t, c.Set(ctx, "f", page, 0))
	for _, k := range []string{"d", "e", "f"} {
		_, ok = c.Get(ctx, k)
		assert.True(t, ok, "deleted entries give their bytes back: %s", k)
	}

	assert.NoError(t, c.Set(ctx, "d", "", 0))
	assert.NoError(t, c.Set(ctx, "g", "", 0))
	_, ok = c.Get(ctx, "e")
	assert.True(t, ok, "a replaced value is counted at its new size")

	assert.NoError(t, c.Flush(ctx))
	assert.Zero(t, c.bytes)
}

// Small entries are not free: each one counts its bookkeeping, so a cache of
// empty pages stays bounded.
func TestMemoryBytes_CountsEachEntry(t *testing.T) {
	ctx := context.Background()
	c := NewMemoryBytes[int, string](10*entryOverhead, 0, func(string) int64 { return 0 })
	for i := range 100 {
		assert.NoError(t, c.Set(ctx, i, "", 0))
	}
	assert.Equal(t, 10, c.ll.Len())
}

// A value larger than the whole bound is not kept, and it evicts nothing: one
// oversized page must not empty the cache every tenant shares. A key that
// held a smaller value before loses it, since that value is out of date.
func TestMemoryBytes_OversizedSetKeepsTheOthers(t *testing.T) {
	ctx := context.Background()
	c := NewMemoryBytes[string, string](3*(1000+entryOverhead), 0, func(v string) int64 { return int64(len(v)) })
	page := strings.Repeat("x", 1000)
	for _, k := range []string{"a", "b"} {
		assert.NoError(t, c.Set(ctx, k, page, 0))
	}

	assert.NoError(t, c.Set(ctx, "huge", strings.Repeat("x", 10000), 0))
	assert.NoError(t, c.Set(ctx, "b", strings.Repeat("x", 10000), 0))

	_, ok := c.Get(ctx, "a")
	assert.True(t, ok, "an oversized value evicts nothing")
	_, ok = c.Get(ctx, "huge")
	assert.False(t, ok, "an oversized value is not kept")
	_, ok = c.Get(ctx, "b")
	assert.False(t, ok, "the key's earlier value goes")
	assert.Equal(t, int64(1000+entryOverhead), c.bytes)
}
