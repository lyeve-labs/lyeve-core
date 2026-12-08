package db_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/cache"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
)

// heldCache is a real cache whose next Set after arm waits for release, so a
// test can make a fill land after a write has committed and flushed.
type heldCache[V any] struct {
	cache.Cache[string, V]
	armed   atomic.Bool
	reached chan struct{}
	release chan struct{}
}

func newHeldCache[V any]() *heldCache[V] {
	return &heldCache[V]{
		Cache:   cache.NewMemory[string, V](100, 0),
		reached: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (c *heldCache[V]) arm() { c.armed.Store(true) }

func (c *heldCache[V]) Set(ctx context.Context, key string, value V, ttl time.Duration) error {
	if c.armed.CompareAndSwap(true, false) {
		close(c.reached)
		<-c.release
	}
	return c.Cache.Set(ctx, key, value, ttl)
}

// fillRaceStore seeds one row through an uncached store and returns a cached
// store over the same table, with both caches held, and the seeded row.
func fillRaceStore(t *testing.T, pool db.DB, schemaName string) (*db.ContentStore, *heldCache[*domain.Content], *heldCache[[]*domain.Content], *domain.Content) {
	t.Helper()
	ctx := context.Background()
	reg := newTestRegistry(t, pool)
	sc := &domain.Schema{Name: schemaName, Fields: []domain.SchemaField{{Name: "title", FieldType: "text"}}}
	if err := reg.Upsert(ctx, sc); err != nil {
		t.Fatalf("reg.Upsert: %v", err)
	}
	t.Cleanup(func() { _ = reg.Delete(ctx, schemaName) })

	row, err := db.NewContentStore(pool, reg.Source()).Insert(ctx, schemaName, map[string]any{"title": "before"})
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	items := newHeldCache[*domain.Content]()
	lists := newHeldCache[[]*domain.Content]()
	return db.NewContentStoreWithCache(pool, reg.Source(), items, lists), items, lists, row
}

// A read whose query ran before a write committed must not leave its row in
// the item cache once the write has flushed, or every later read answers the
// old row and every update of it is refused as a conflict until the TTL.
func TestContentStore_GetByIDFillAfterWriteFlush_DoesNotKeepOldRow(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		store, items, _, row := fillRaceStore(t, pool, "fill_race_item")
		ctx := context.Background()

		items.arm()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := store.GetByID(ctx, "fill_race_item", row.ID); err != nil {
				t.Errorf("GetByID (racing fill): %v", err)
			}
		}()
		<-items.reached

		if _, err := store.Update(ctx, "fill_race_item", row.ID, map[string]any{"title": "after"}, row.UpdatedAt); err != nil {
			t.Fatalf("Update: %v", err)
		}
		close(items.release)
		wg.Wait()

		got, err := store.GetByID(ctx, "fill_race_item", row.ID)
		if err != nil {
			t.Fatalf("GetByID: %v", err)
		}
		if got.Data["title"] != "after" {
			t.Errorf("GetByID after the write read title %v, want after", got.Data["title"])
		}
	})
}

// The list fill has the same window: a page read before a write committed
// must not stay cached once the write has flushed.
func TestContentStore_ListFillAfterWriteFlush_DoesNotKeepOldPage(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		store, _, lists, row := fillRaceStore(t, pool, "fill_race_list")
		ctx := context.Background()

		lists.arm()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := store.List(ctx, "fill_race_list", 25, 0, nil); err != nil {
				t.Errorf("List (racing fill): %v", err)
			}
		}()
		<-lists.reached

		if _, err := store.Update(ctx, "fill_race_list", row.ID, map[string]any{"title": "after"}, row.UpdatedAt); err != nil {
			t.Fatalf("Update: %v", err)
		}
		close(lists.release)
		wg.Wait()

		page, err := store.List(ctx, "fill_race_list", 25, 0, nil)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(page) != 1 {
			t.Fatalf("List after the write read %d rows, want 1", len(page))
		}
		if page[0].Data["title"] != "after" {
			t.Errorf("List after the write read title %v, want after", page[0].Data["title"])
		}
	})
}

// GetByIDs fills the same item cache, from a batch read, and has the same
// window.
func TestContentStore_GetByIDsFillAfterWriteFlush_DoesNotKeepOldRow(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		store, items, _, row := fillRaceStore(t, pool, "fill_race_batch")
		ctx := context.Background()

		items.arm()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := store.GetByIDs(ctx, "fill_race_batch", []uuid.UUID{row.ID}); err != nil {
				t.Errorf("GetByIDs (racing fill): %v", err)
			}
		}()
		<-items.reached

		if _, err := store.Update(ctx, "fill_race_batch", row.ID, map[string]any{"title": "after"}, row.UpdatedAt); err != nil {
			t.Fatalf("Update: %v", err)
		}
		close(items.release)
		wg.Wait()

		got, err := store.GetByID(ctx, "fill_race_batch", row.ID)
		if err != nil {
			t.Fatalf("GetByID: %v", err)
		}
		if got.Data["title"] != "after" {
			t.Errorf("GetByID after the write read title %v, want after", got.Data["title"])
		}
	})
}
