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

func held(items *cache.MemoryCache[string, *domain.Content], lists *cache.MemoryCache[string, []*domain.Content]) []string {
	var out []string
	for _, k := range cachedKeys {
		_, item := items.Get(context.Background(), k)
		_, list := lists.Get(context.Background(), k)
		if item && list {
			out = append(out, k)
		}
	}
	return out
}

// A write on another replica drops only the tenant and schema it names, and
// every other tenant's and schema's entries stay cached here.
func TestReplicaSync_ContentFlushDropsOnlyTheNamedTenantAndSchema(t *testing.T) {
	r, items, lists := contentFlushFixture(t)
	r.flushContent(context.Background(), flushMessage(t, contentFlushKey(db.Invalidation{Tenant: "t1", Schema: "posts"})))
	assert.Equal(t, cachedKeys[2:], held(items, lists))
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
			assert.Empty(t, held(items, lists))
		})
	}
}
