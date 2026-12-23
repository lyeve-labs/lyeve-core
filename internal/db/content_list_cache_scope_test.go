package db_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/cache"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
)

// cachedStore is a store with both read caches, over schemas.
func cachedStore(pool db.DB, schemas *testRegistry) *db.ContentStore {
	return db.NewContentStoreWithCache(pool, schemas.Source(),
		cache.NewMemory[string, *domain.Content](100, 0), cache.NewMemory[string, []*domain.Content](100, 0))
}

// A write in one tenant drops only that tenant's cached lists. Another
// tenant's page of the same type is still served from the cache, and the
// message to the other replicas names the writing tenant alone.
func TestContentStore_WriteKeepsAnotherTenantsCachedList_AllDialects(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctxA := tenant.WithID(context.Background(), "lc_scope_a")
		ctxB := tenant.WithID(context.Background(), "lc_scope_b")
		schemas := newTestRegistry(t, pool)
		sc := &domain.Schema{Name: "lc_scope_pages", Fields: []domain.SchemaField{{Name: "title", FieldType: "text"}}}
		require.NoError(t, schemas.Upsert(context.Background(), sc))
		t.Cleanup(func() { _ = schemas.Delete(context.Background(), sc.Name) })
		store := cachedStore(pool, schemas)
		var told []db.Invalidation
		store.OnInvalidate(func(_ context.Context, inv db.Invalidation) { told = append(told, inv) })

		_, err := store.Insert(ctxB, sc.Name, map[string]any{"title": "b"})
		require.NoError(t, err)
		_, err = store.List(ctxB, sc.Name, 10, 0, nil)
		require.NoError(t, err)
		hits := store.ListCacheHits.Load()

		told = nil
		_, err = store.Insert(ctxA, sc.Name, map[string]any{"title": "a"})
		require.NoError(t, err)
		page, err := store.List(ctxB, sc.Name, 10, 0, nil)
		require.NoError(t, err)
		assert.Len(t, page, 1)
		assert.Equal(t, hits+1, store.ListCacheHits.Load(), "tenant B's page is served from the cache after tenant A writes")
		assert.Equal(t, []db.Invalidation{{Schema: sc.Name, Tenant: "lc_scope_a"}}, told)

		_, err = store.Insert(ctxB, sc.Name, map[string]any{"title": "b2"})
		require.NoError(t, err)
		page, err = store.List(ctxB, sc.Name, 10, 0, nil)
		require.NoError(t, err)
		assert.Len(t, page, 2, "tenant B's own write drops its page")
	})
}

// A write drops the cached lists of the type it wrote. A list of another
// type reads no row of the written one, so its page stays cached.
func TestContentStore_WriteKeepsAnotherTypesCachedList_AllDialects(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		schemas := newTestRegistry(t, pool)
		for _, name := range []string{"lc_type_a", "lc_type_b"} {
			require.NoError(t, schemas.Upsert(ctx, &domain.Schema{Name: name, Fields: []domain.SchemaField{{Name: "title", FieldType: "text"}}}))
			t.Cleanup(func() { _ = schemas.Delete(context.Background(), name) })
		}
		store := cachedStore(pool, schemas)

		_, err := store.List(ctx, "lc_type_b", 10, 0, nil)
		require.NoError(t, err)
		_, err = store.List(ctx, "lc_type_a", 10, 0, nil)
		require.NoError(t, err)
		hits := store.ListCacheHits.Load()

		_, err = store.Insert(ctx, "lc_type_a", map[string]any{"title": "a"})
		require.NoError(t, err)
		_, err = store.List(ctx, "lc_type_b", 10, 0, nil)
		require.NoError(t, err)
		assert.Equal(t, hits+1, store.ListCacheHits.Load(), "the other type's page is served from the cache")
		page, err := store.List(ctx, "lc_type_a", 10, 0, nil)
		require.NoError(t, err)
		assert.Len(t, page, 1, "the written type's page is read again")
		assert.Equal(t, hits+1, store.ListCacheHits.Load())
	})
}

// A list that populates a relation is cached as its own rows only. The
// related row comes from the item cache or the database, so an update of the
// related type shows on the next read of the cached page.
func TestContentStore_PopulatedListShowsAnUpdatedRelatedRow_AllDialects(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		schemas := newTestRegistry(t, pool)
		require.NoError(t, schemas.Upsert(ctx, &domain.Schema{Name: "lc_authors", Fields: []domain.SchemaField{{Name: "name", FieldType: "text"}}}))
		t.Cleanup(func() { _ = schemas.Delete(context.Background(), "lc_authors") })
		require.NoError(t, schemas.Upsert(ctx, &domain.Schema{Name: "lc_posts", Fields: []domain.SchemaField{
			{Name: "author", FieldType: "relation", RelationTo: "lc_authors", RelationType: domain.RelBelongsTo},
		}}))
		t.Cleanup(func() { _ = schemas.Delete(context.Background(), "lc_posts") })
		store := cachedStore(pool, schemas)

		author, err := store.Insert(ctx, "lc_authors", map[string]any{"name": "before"})
		require.NoError(t, err)
		_, err = store.Insert(ctx, "lc_posts", map[string]any{domain.FKColumn("author", ""): author.ID.String()})
		require.NoError(t, err)
		authorName := func() any {
			t.Helper()
			page, err := store.List(ctx, "lc_posts", 10, 0, nil)
			require.NoError(t, err)
			require.Len(t, page, 1)
			require.NoError(t, store.PopulateWithConfigBatch(ctx, page, domain.PopulateConfig{Paths: []string{"author"}}))
			populated, ok := page[0].Data["author"].(map[string]any)
			require.True(t, ok, "author populated: %#v", page[0].Data["author"])
			return populated["name"]
		}
		require.Equal(t, "before", authorName())

		_, err = store.Update(ctx, "lc_authors", author.ID, map[string]any{"name": "after"}, time.Time{})
		require.NoError(t, err)
		hits := store.ListCacheHits.Load()
		assert.Equal(t, "after", authorName())
		assert.Equal(t, hits+1, store.ListCacheHits.Load(), "the page of posts stays cached")
	})
}
