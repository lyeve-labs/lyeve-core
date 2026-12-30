package enginehost

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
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

// A plugin that announces its own status changes projects them through
// ProjectContentStatus, so the write has to land exactly where
// SetContentStatus writes and announce nothing. SetContentStatus keeps its
// one after_update per write.
func TestEngineHost_ProjectContentStatusWritesAndAnnouncesNothing(t *testing.T) {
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
			ctx := context.Background()
			h := NewHost(pool, pool.SQLDB(), nil, hooks.NewRegistry(), "test").(*engineHost)
			engine := schemaengine.New(h)
			h.RegisterSchemaEngine(engine)
			const schema = "projected_posts"
			def, err := json.Marshal(core.Schema{
				Name:             schema,
				WithDraftPublish: true,
				Fields:           []core.SchemaField{{Name: "title", FieldType: "text"}},
			})
			require.NoError(t, err)
			require.NoError(t, engine.Apply(ctx, schema, def))

			var updates atomic.Int32
			sub := h.Hooks().Subscribe("*", core.AfterUpdate, func(context.Context, core.Event) error {
				updates.Add(1)
				return nil
			})
			defer sub.Unsubscribe()

			id := uuid.New()
			require.NoError(t, h.UpsertContent(ctx, schema, id, map[string]any{"title": "launch"}))
			status := func() string {
				row, err := h.contentStore.GetByID(ctx, schema, id)
				require.NoError(t, err)
				return row.Data["_status"].(string)
			}

			var pj core.ContentStatusProjector = h
			require.NoError(t, pj.ProjectContentStatus(ctx, schema, id, core.ContentStatusDraft))
			assert.Equal(t, core.ContentStatusDraft, status())
			require.NoError(t, pj.ProjectContentStatus(ctx, schema, id, core.ContentStatusPublished))
			assert.Equal(t, core.ContentStatusPublished, status())
			assert.Zero(t, updates.Load(), "a projection announces nothing")

			require.NoError(t, h.SetContentStatus(ctx, schema, id, core.ContentStatusArchived))
			assert.Equal(t, core.ContentStatusArchived, status())
			assert.Equal(t, int32(1), updates.Load(), "SetContentStatus still announces its write once")

			assert.ErrorIs(t, pj.ProjectContentStatus(ctx, schema, uuid.New(), core.ContentStatusDraft), core.ErrNotFound)
			assert.ErrorIs(t, pj.ProjectContentStatus(ctx, schema, id, "live"), core.ErrValidation)
			assert.ErrorIs(t, pj.ProjectContentStatus(ctx, "never_defined", id, core.ContentStatusDraft), core.ErrNotFound)
		})
	}
}

// A plugin receives a scoped host, so the projection has to reach the engine
// through it.
func TestScopedHost_ForwardsProjectContentStatus(t *testing.T) {
	var pj core.ContentStatusProjector = core.NewScopedHost(&engineHost{}, "content", core.CapDBWrite)
	err := pj.ProjectContentStatus(context.Background(), "posts", uuid.New(), core.ContentStatusDraft)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "content writer not wired", "the call reached the engine host")
}

// A plugin writes through the host from a request or from a job of its own.
// The after_update names whoever the context authenticated: the owner when an
// admin token made the call, and nobody when no caller did.
func TestEngineHost_SetContentStatusNamesTheActor(t *testing.T) {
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
			ctx := context.Background()
			h := NewHost(pool, pool.SQLDB(), nil, hooks.NewRegistry(), "test").(*engineHost)
			engine := schemaengine.New(h)
			h.RegisterSchemaEngine(engine)
			const schema = "actor_posts"
			def, err := json.Marshal(core.Schema{
				Name:             schema,
				WithDraftPublish: true,
				Fields:           []core.SchemaField{{Name: "title", FieldType: "text"}},
			})
			require.NoError(t, err)
			require.NoError(t, engine.Apply(ctx, schema, def))

			var actors, kinds []string
			sub := h.Hooks().Subscribe(schema, core.AfterUpdate, func(_ context.Context, e core.Event) error {
				actors = append(actors, e.ActorID)
				kinds = append(kinds, e.ActorKind)
				return nil
			})
			defer sub.Unsubscribe()

			id := uuid.New()
			require.NoError(t, h.UpsertContent(ctx, schema, id, map[string]any{"title": "launch"}))

			require.NoError(t, h.SetContentStatus(ctx, schema, id, core.ContentStatusPublished))
			owner := uuid.NewString()
			asToken := context.WithValue(ctx, core.ClaimsKey, &core.AuthClaims{
				UserID: owner, Roles: []string{"admin"}, TokenType: "admin_token", AdminTokenID: uuid.NewString(),
			})
			require.NoError(t, h.SetContentStatus(asToken, schema, id, core.ContentStatusArchived))

			assert.Equal(t, []string{"", owner}, actors)
			assert.Equal(t, []string{"", core.ActorKindAdminToken}, kinds)
		})
	}
}

// Another replica can hold the row in its cache from before a status change
// made here, and two plugins can move one row at once. The event names the
// status its own write replaced either way.
func TestEngineHost_SetContentStatusNamesTheStatusItReplaced(t *testing.T) {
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
			ctx := context.Background()
			h := NewHost(pool, pool.SQLDB(), nil, hooks.NewRegistry(), "test").(*engineHost)
			engine := schemaengine.New(h)
			h.RegisterSchemaEngine(engine)
			const schema = "replaced_posts"
			def, err := json.Marshal(core.Schema{
				Name:             schema,
				WithDraftPublish: true,
				Fields:           []core.SchemaField{{Name: "title", FieldType: "text"}},
			})
			require.NoError(t, err)
			require.NoError(t, engine.Apply(ctx, schema, def))
			elsewhere := db.NewContentStore(pool, core.LazySchemaSource(h.SchemaSource))
			h.WithContentStore(db.NewContentStoreWithCache(pool, core.LazySchemaSource(h.SchemaSource),
				cache.NewMemory[string, *domain.Content](100, 0), cache.NewMemory[string, []*domain.Content](100, 0)))

			var mu sync.Mutex
			replaced := map[any]int{}
			var title any
			sub := h.Hooks().Subscribe(schema, core.AfterUpdate, func(_ context.Context, e core.Event) error {
				mu.Lock()
				defer mu.Unlock()
				replaced[e.OldData[core.ContentStatusKey]]++
				title = e.OldData["title"]
				return nil
			})
			defer sub.Unsubscribe()

			id := uuid.New()
			require.NoError(t, h.UpsertContent(ctx, schema, id, map[string]any{"title": "launch", core.ContentStatusKey: core.ContentStatusPublished}))
			_, err = h.contentStore.GetByID(ctx, schema, id)
			require.NoError(t, err)
			_, err = elsewhere.SetStatus(ctx, schema, id, core.ContentStatusDraft)
			require.NoError(t, err)
			_, err = elsewhere.Update(ctx, schema, id, map[string]any{"title": "relaunch"}, time.Time{})
			require.NoError(t, err)
			clear(replaced)
			require.NoError(t, h.SetContentStatus(ctx, schema, id, core.ContentStatusArchived))
			require.Equal(t, map[any]int{core.ContentStatusDraft: 1}, replaced, "the cached row was published")
			require.Equal(t, "relaunch", title)

			// Each status written is replaced once, except the last one.
			clear(replaced)
			const each = 20
			var wg sync.WaitGroup
			for _, status := range []string{core.ContentStatusPublished, core.ContentStatusDraft} {
				for range 2 {
					wg.Go(func() {
						for range each {
							assert.NoError(t, h.SetContentStatus(ctx, schema, id, status))
						}
					})
				}
			}
			wg.Wait()
			last, err := h.contentStore.GetCurrent(ctx, schema, id)
			require.NoError(t, err)
			want := map[any]int{core.ContentStatusArchived: 1, core.ContentStatusPublished: 2 * each, core.ContentStatusDraft: 2 * each}
			want[last.Data[core.ContentStatusKey]]--
			assert.Equal(t, want, replaced)
		})
	}
}
