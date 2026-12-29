package runtime

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/cache"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/cluster"
)

// cachedKeys are an item and a list entry for three tenant and schema pairs,
// spelled as the content store keys them.
var cachedKeys = []string{
	"t1:posts:00000000-0000-0000-0000-000000000001",
	"t1:posts:l=25:o=0",
	"t2:posts:00000000-0000-0000-0000-000000000002",
	"t2:posts:l=25:o=0",
	"t1:pages:00000000-0000-0000-0000-000000000003",
	"t1:pages:l=25:o=0",
}

func contentFlushFixture(t *testing.T) (*replicaSync, *cache.MemoryCache[string, *domain.Content], *cache.MemoryCache[string, []*domain.Content]) {
	t.Helper()
	items := cache.NewMemory[string, *domain.Content](100, 0)
	lists := cache.NewMemory[string, []*domain.Content](100, 0)
	ctx := context.Background()
	for _, k := range cachedKeys {
		require.NoError(t, items.Set(ctx, k, &domain.Content{}, 0))
		require.NoError(t, lists.Set(ctx, k, []*domain.Content{}, 0))
	}
	r := newReplicaSync("", slog.Default())
	r.wireContent(db.NewContentStoreWithCache(nil, nil, items, lists))
	return r, items, lists
}

func flushMessage(t *testing.T, keys ...string) cluster.Message {
	t.Helper()
	b, err := json.Marshal(cluster.KeysPayload{Keys: keys})
	require.NoError(t, err)
	return cluster.Message{Topic: topicContentFlush, Payload: b}
}

// held answers the keys still cached in c.
func held[V any](c *cache.MemoryCache[string, V]) []string {
	var out []string
	for _, k := range cachedKeys {
		if _, ok := c.Get(context.Background(), k); ok {
			out = append(out, k)
		}
	}
	return out
}

// A write on another replica drops the items and lists of the tenant and
// schema it names, the scope the writing replica dropped. Every other
// tenant's entries and the tenant's other types stay cached here.
func TestReplicaSync_ContentFlushDropsOnlyTheNamedTenant(t *testing.T) {
	r, items, lists := contentFlushFixture(t)
	r.flushContent(context.Background(), flushMessage(t, contentFlushKey(db.Invalidation{Tenant: "t1", Schema: "posts"})))
	assert.Equal(t, []string{cachedKeys[2], cachedKeys[3], cachedKeys[4], cachedKeys[5]}, held(items))
	assert.Equal(t, []string{cachedKeys[2], cachedKeys[3], cachedKeys[4], cachedKeys[5]}, held(lists))
}

// A write that changed several types of one tenant, such as a delete, drops
// every item and list of that tenant.
func TestReplicaSync_ContentFlushOfATenantDropsItsEveryType(t *testing.T) {
	r, items, lists := contentFlushFixture(t)
	r.flushContent(context.Background(), flushMessage(t, contentFlushKey(db.Invalidation{Tenant: "t1"})))
	assert.Equal(t, []string{cachedKeys[2], cachedKeys[3]}, held(items))
	assert.Equal(t, []string{cachedKeys[2], cachedKeys[3]}, held(lists))
}

// A message that names no tenant and schema, which an earlier release sends
// and a write past the store sends, drops every cache.
func TestReplicaSync_ContentFlushWithoutAScopeDropsEverything(t *testing.T) {
	for name, msg := range map[string]cluster.Message{
		"every":          flushMessage(t, contentFlushKey(db.Invalidation{Schema: "posts", Every: true})),
		"schema only":    flushMessage(t, "posts"),
		"no keys":        flushMessage(t),
		"unreadable":     {Topic: topicContentFlush, Payload: json.RawMessage(`[`)},
		"one of several": flushMessage(t, "t1:posts", "pages"),
	} {
		t.Run(name, func(t *testing.T) {
			r, items, lists := contentFlushFixture(t)
			r.flushContent(context.Background(), msg)
			assert.Empty(t, held(items))
			assert.Empty(t, held(lists))
		})
	}
}
