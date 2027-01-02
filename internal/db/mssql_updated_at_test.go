package db_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A racing writer compares updated_at to learn that a row moved, so two writes
// within one millisecond have to leave different values. The server's clock
// can stand still for longer than that, whichever function reads it.
func TestContentStore_EveryWriteMovesUpdatedAtOnMSSQL(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mssql") {
		t.Skip("CI_DIALECT != mssql")
	}
	pool := testdb.MSSQL(t)
	ctx := context.Background()
	schemas := newTestRegistry(t, pool)
	require.NoError(t, schemas.Upsert(ctx, &domain.Schema{
		Name:             "clock_probe",
		WithCreatedAt:    true,
		WithUpdatedAt:    true,
		WithDraftPublish: true,
		Fields:           []domain.SchemaField{{Name: "title", FieldType: "text"}},
	}))
	store := db.NewContentStore(pool, schemas.Source())
	last, err := store.Insert(ctx, "clock_probe", map[string]any{"title": "a"})
	require.NoError(t, err)

	within := 0
	for i := range 200 {
		var next *domain.Content
		if i%2 == 0 {
			next, err = store.Update(ctx, "clock_probe", last.ID, map[string]any{"title": "b"}, last.UpdatedAt)
			require.NoError(t, err)
		} else {
			_, err = store.SetStatus(ctx, "clock_probe", last.ID, core.ContentStatusPublished)
			require.NoError(t, err)
			next, err = store.GetByID(ctx, "clock_probe", last.ID)
			require.NoError(t, err)
		}
		require.True(t, next.UpdatedAt.After(last.UpdatedAt), "write %d left updated_at at %s", i, last.UpdatedAt.Format(time.RFC3339Nano))
		if next.UpdatedAt.Sub(last.UpdatedAt) < time.Millisecond {
			within++
		}
		last = next
	}
	t.Logf("%d of 200 writes landed within a millisecond of the one before", within)

	// A row stamped ahead of the clock still moves, and forward.
	ahead := time.Now().UTC().Add(time.Hour).Truncate(100 * time.Nanosecond)
	_, err = pool.Exec(ctx, `UPDATE `+core.TableName("clock_probe")+` SET updated_at = $1 WHERE id = $2 AND tenant_id = $3`, ahead, last.ID, core.TenantIDFromCtx(ctx))
	require.NoError(t, err)
	next, err := store.Update(ctx, "clock_probe", last.ID, map[string]any{"title": "c"}, ahead)
	require.NoError(t, err)
	assert.Equal(t, 100*time.Nanosecond, next.UpdatedAt.Sub(ahead))
}
