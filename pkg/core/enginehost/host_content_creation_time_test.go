package enginehost

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/internal/testsupply/schemaengine"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A content entry's row keeps the time the entry was created, which the
// content plugin's projection carries. Without it every row a transaction
// inserts on Postgres shares the transaction's start, and the newest-first
// order a reader asks for falls to the random id. Only the projection sets
// the time, only when it inserts the row, and only from a time value, so a
// later projection, another plugin's write and a value decoded from a request
// body all leave it alone.
func TestProjectContentAs_KeepsTheEntryCreationTime(t *testing.T) {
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
			const schema = "dated_posts"
			def, err := json.Marshal(core.Schema{Name: schema, Fields: []core.SchemaField{{Name: "title", FieldType: "text"}}})
			require.NoError(t, err)
			require.NoError(t, engine.Apply(ctx, schema, def))

			createdAt := func(id uuid.UUID) time.Time {
				t.Helper()
				row, err := h.contentStore.GetByID(ctx, schema, id)
				require.NoError(t, err)
				return row.CreatedAt.UTC()
			}

			first := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
			second := first.Add(time.Millisecond)
			older, newer := uuid.New(), uuid.New()
			require.NoError(t, core.SerializeWrite(ctx, h, "test.dated:"+schema, func(ctx context.Context) error {
				if err := h.ProjectContentAs(ctx, core.ContentPluginName, schema, older, map[string]any{"title": "older", "created_at": first}); err != nil {
					return err
				}
				return h.ProjectContentAs(ctx, core.ContentPluginName, schema, newer, map[string]any{"title": "newer", "created_at": second})
			}))
			assert.Equal(t, first, createdAt(older))
			assert.Equal(t, second, createdAt(newer))
			rows, err := h.contentStore.ListPage(ctx, schema, db.ListQuery{Rows: core.RowReach{All: true}, Limit: 10})
			require.NoError(t, err)
			require.Len(t, rows, 2)
			assert.Equal(t, []uuid.UUID{newer, older}, []uuid.UUID{rows[0].ID, rows[1].ID}, "newest first")

			require.NoError(t, h.ProjectContentAs(ctx, core.ContentPluginName, schema, older,
				map[string]any{"title": "older, edited", "created_at": second.Add(time.Hour)}))
			edited, err := h.contentStore.GetByID(ctx, schema, older)
			require.NoError(t, err)
			assert.Equal(t, "older, edited", edited.Data["title"])
			assert.Equal(t, first, edited.CreatedAt.UTC(), "an update moved the creation time")

			defaulted := func(id uuid.UUID) {
				t.Helper()
				assert.WithinDuration(t, time.Now(), createdAt(id), time.Hour, "the row did not take the column default")
			}
			bare := uuid.New()
			require.NoError(t, h.ProjectContentAs(ctx, core.ContentPluginName, schema, bare, map[string]any{"title": "bare"}))
			defaulted(bare)

			fromBody := uuid.New()
			require.NoError(t, h.ProjectContentAs(ctx, core.ContentPluginName, schema, fromBody,
				map[string]any{"title": "from a body", "created_at": first.Format(time.RFC3339Nano)}))
			defaulted(fromBody)

			byOther := uuid.New()
			require.NoError(t, h.UpsertContentAs(ctx, "other-plugin", schema, byOther, map[string]any{"title": "other", "created_at": first}))
			defaulted(byOther)
		})
	}
}
