//go:build !mutest

package db_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// The rows a caller reaches are decided in the read that fetches them, so a
// narrowed relation costs the statement a whole one does, and a row outside
// the reach is null whether or not the item cache holds it.
func TestContentStore_PopulateReadsANarrowedRelationInOneStatement(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		schemas := newTestRegistry(t, pool)
		require.NoError(t, schemas.Upsert(ctx, &domain.Schema{Name: "reach_covers", WithOwner: true,
			Fields: []domain.SchemaField{{Name: "title", FieldType: "text"}}}))
		require.NoError(t, schemas.Upsert(ctx, &domain.Schema{Name: "reach_albums", Fields: []domain.SchemaField{
			{Name: "cover", FieldType: "relation", RelationTo: "reach_covers", RelationType: core.RelBelongsTo}}}))
		counter := &countingDB{DB: pool}
		store := db.NewContentStore(counter, schemas.Source())

		person, other := uuid.New(), uuid.New()
		var albums []uuid.UUID
		for _, owner := range []uuid.UUID{person, other} {
			cover, err := store.Insert(db.WithWriter(ctx, db.Writer{Owner: owner}), "reach_covers", map[string]any{"title": "c"})
			require.NoError(t, err)
			// The read puts the row in the item cache.
			_, err = store.GetByID(ctx, "reach_covers", cover.ID)
			require.NoError(t, err)
			album, err := store.Insert(ctx, "reach_albums", map[string]any{"cover": cover.ID})
			require.NoError(t, err)
			albums = append(albums, album.ID)
		}
		gate := func(context.Context, domain.SchemaField) (func(map[string]any) map[string]any, func(string) bool, bool, core.RowReach, bool) {
			whole := func(data map[string]any) map[string]any { return data }
			return whole, nil, true, core.RowReach{Owner: person}, true
		}
		var items []*domain.Content
		for _, id := range albums {
			item, err := store.GetByID(ctx, "reach_albums", id)
			require.NoError(t, err)
			items = append(items, item)
		}
		counter.reset()
		require.NoError(t, store.PopulateStrict(ctx, items, domain.PopulateConfig{Paths: []string{"cover"}}, nil, gate))
		assert.Equal(t, 1, counter.queryCalls+counter.queryRowCalls, "statements")
		require.IsType(t, map[string]any{}, items[0].Data["cover"])
		assert.Nil(t, items[1].Data["cover"], "another owner's row")
	})
}
