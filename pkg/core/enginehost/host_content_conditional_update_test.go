package enginehost

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/cache"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/internal/testsupply/schemaengine"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A plugin that judges a row and then writes it passes the updated_at it
// judged. The write lands while the row is still that row, and answers a
// conflict once another write moved it, before or while the before_update
// subscribers run.
func TestPluginContentUpdateAt_WritesOnlyTheRowItWasReadAt(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, name := range []string{"postgres", "mysql", "mssql"} {
		t.Run(name, func(t *testing.T) {
			if !testdb.ShouldTest(name) {
				t.Skipf("CI_DIALECT != %s", name)
			}
			var pool db.DB
			switch name {
			case "mysql":
				pool = testdb.MySQL(t)
			case "mssql":
				pool = testdb.MSSQL(t)
			default:
				pool = testdb.Postgres(t)
			}
			ctx := core.WithTenantID(context.Background(), "tenant-a")
			h := NewHost(pool, pool.SQLDB(), nil, hooks.NewRegistry(), "test").(*engineHost)
			engine := schemaengine.New(h)
			h.RegisterSchemaEngine(engine)
			const schema = "judged_records"
			def, err := json.Marshal(core.Schema{Name: schema, WithSoftDelete: true, Fields: []core.SchemaField{{Name: "title", FieldType: "text"}}})
			require.NoError(t, err)
			require.NoError(t, engine.Apply(ctx, schema, def))

			asked := 0
			onUpdate := func(context.Context) error { return nil }
			sub := h.Hooks().Subscribe(schema, core.BeforeUpdate, func(ctx context.Context, e core.Event) error {
				asked++
				assert.Equal(t, "flow", e.Plugin)
				return onUpdate(ctx)
			})
			defer sub.Unsubscribe()

			// read answers the row as a plugin's own SQL reads it.
			read := func(id uuid.UUID) (string, time.Time) {
				t.Helper()
				row, err := pool.QueryRow(context.Background(), `SELECT title, updated_at FROM `+core.TableName(schema)+` WHERE id = $1`, id)
				require.NoError(t, err)
				var title string
				var at time.Time
				require.NoError(t, row.Scan(&title, &at))
				return title, at
			}
			insert := func() uuid.UUID {
				t.Helper()
				id := uuid.New()
				require.NoError(t, h.contentStore.UpsertContent(ctx, schema, id, map[string]any{"title": "kept"}))
				return id
			}
			race := func(id uuid.UUID) {
				t.Helper()
				_, err := h.contentStore.Update(ctx, schema, id, map[string]any{"title": "raced"}, time.Time{})
				require.NoError(t, err)
			}
			flow := core.NewScopedHost(h, "flow", core.CapAll)
			patch := map[string]any{"title": "patched"}

			t.Run("an unmoved row is written", func(t *testing.T) {
				id := insert()
				_, at := read(id)
				require.NoError(t, flow.UpdateContentAt(ctx, schema, id, patch, at))
				title, after := read(id)
				assert.Equal(t, "patched", title)
				assert.False(t, after.Equal(at), "the write left updated_at where it was")
				require.ErrorIs(t, flow.UpdateContentAt(ctx, schema, id, patch, at), core.ErrConflict,
					"the same updated_at wrote twice")
			})

			t.Run("a moved row is a conflict and asks nobody", func(t *testing.T) {
				id := insert()
				_, at := read(id)
				race(id)
				asked = 0
				err := flow.UpdateContentAt(ctx, schema, id, patch, at)
				require.ErrorIs(t, err, core.ErrConflict)
				assert.NotErrorIs(t, err, core.ErrNotFound)
				assert.Zero(t, asked)
				title, _ := read(id)
				assert.Equal(t, "raced", title)
				require.ErrorIs(t, flow.UpdateContentAt(ctx, schema, id, map[string]any{}, at), core.ErrConflict,
					"an empty patch hid the move")
			})

			t.Run("a row that moves while a subscriber runs is a conflict", func(t *testing.T) {
				id := insert()
				_, at := read(id)
				onUpdate = func(context.Context) error { race(id); return nil }
				defer func() { onUpdate = func(context.Context) error { return nil } }()
				require.ErrorIs(t, flow.UpdateContentAt(ctx, schema, id, patch, at), core.ErrConflict)
				title, _ := read(id)
				assert.Equal(t, "raced", title)
			})

			t.Run("a deleted row is not found", func(t *testing.T) {
				id := insert()
				_, at := read(id)
				onUpdate = func(ctx context.Context) error { return h.contentStore.Delete(ctx, schema, id) }
				defer func() { onUpdate = func(context.Context) error { return nil } }()
				err := flow.UpdateContentAt(ctx, schema, id, patch, at)
				require.ErrorIs(t, err, core.ErrNotFound, "deleted while the subscriber ran")
				assert.NotErrorIs(t, err, core.ErrConflict)
				require.ErrorIs(t, flow.UpdateContentAt(ctx, schema, id, patch, at), core.ErrNotFound)
				title, _ := read(id)
				assert.Equal(t, "kept", title)
			})

			t.Run("another tenant's row is not found", func(t *testing.T) {
				id := insert()
				_, at := read(id)
				other := core.WithTenantID(context.Background(), "tenant-b")
				require.ErrorIs(t, flow.UpdateContentAt(other, schema, id, patch, at), core.ErrNotFound)
				title, _ := read(id)
				assert.Equal(t, "kept", title)
			})

			t.Run("a subscriber takes a write lock of its own", func(t *testing.T) {
				id := insert()
				_, at := read(id)
				onUpdate = func(ctx context.Context) error {
					return core.SerializeWrite(ctx, h, "test.subscriber", func(context.Context) error { return nil })
				}
				defer func() { onUpdate = func(context.Context) error { return nil } }()

				// Under the caller's own lock the subscriber is refused.
				err := core.SerializeWrite(ctx, flow, "test.caller", func(ctx context.Context) error {
					return flow.UpdateContent(ctx, schema, id, patch)
				})
				require.ErrorIs(t, err, db.ErrNestedWriteLock)

				require.NoError(t, flow.UpdateContentAt(ctx, schema, id, patch, at))
				title, _ := read(id)
				assert.Equal(t, "patched", title)
			})

			t.Run("a refusal and a missing updated_at write nothing", func(t *testing.T) {
				id := insert()
				_, at := read(id)
				require.ErrorIs(t, flow.UpdateContentAt(ctx, schema, id, patch, time.Time{}), core.ErrValidation)
				onUpdate = func(context.Context) error { return errors.New("not here") }
				defer func() { onUpdate = func(context.Context) error { return nil } }()
				require.ErrorIs(t, flow.UpdateContentAt(ctx, schema, id, patch, at), core.ErrUpdateRefused)
				title, _ := read(id)
				assert.Equal(t, "kept", title)
			})

			t.Run("a cached row older than the caller's read refuses nothing", func(t *testing.T) {
				h.WithContentStore(db.NewContentStoreWithCache(pool, h.SchemaSource(),
					cache.NewMemory[string, *domain.Content](100, time.Minute),
					cache.NewMemory[string, []*domain.Content](100, time.Minute)))
				id := insert()
				_, err := h.contentStore.GetByID(ctx, schema, id)
				require.NoError(t, err)
				uncached := db.NewContentStore(pool, h.SchemaSource())
				_, err = uncached.Update(ctx, schema, id, map[string]any{"title": "written elsewhere"}, time.Time{})
				require.NoError(t, err)

				_, at := read(id)
				require.NoError(t, flow.UpdateContentAt(ctx, schema, id, patch, at))
				got, err := h.contentStore.GetByID(ctx, schema, id)
				require.NoError(t, err)
				assert.Equal(t, "patched", got.Data["title"], "the write left the old row cached")
			})
		})
	}
}
