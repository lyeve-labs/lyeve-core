//go:build !mutest

package db_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// refusedCount wraps a real pool and refuses the related-entries count, the
// way a statement timeout on the join refuses it while the page query that
// follows still runs.
type refusedCount struct {
	db.DB
}

func (p refusedCount) QueryRow(ctx context.Context, q string, args ...any) (*sql.Row, error) {
	if strings.Contains(q, "SELECT COUNT(*)") && strings.Contains(q, " JOIN ") {
		return nil, errors.New("relation count refused")
	}
	return p.DB.QueryRow(ctx, q, args...)
}

// A total of 0 beside a full page tells a client paging by total that there
// is nothing more to fetch. A count that failed is an outage the caller has to
// hear, the way it hears a failed page query.
func TestContentStore_ListRelatedReportsAFailedCount(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		reg := newTestRegistry(t, pool)
		suffix := uuid.NewString()[:8]
		tagsName, postsName := "cnt_tags_"+suffix, "cnt_posts_"+suffix
		rel := domain.SchemaField{Name: "tags", FieldType: "relation", RelationType: domain.RelManyToMany, RelationTo: tagsName}
		for _, sc := range []*domain.Schema{
			{Name: tagsName, Fields: []domain.SchemaField{{Name: "title", FieldType: "text"}}},
			{Name: postsName, Fields: []domain.SchemaField{{Name: "title", FieldType: "text"}, rel}},
		} {
			require.NoError(t, reg.Upsert(ctx, sc), sc.Name)
			name := sc.Name
			t.Cleanup(func() { _ = reg.Delete(ctx, name) })
		}
		store := db.NewContentStore(pool, reg.Source())
		created, err := store.BulkInsert(ctx, tagsName, titledRows(3))
		require.NoError(t, err)
		post, err := store.Insert(ctx, postsName, map[string]any{"title": "t"})
		require.NoError(t, err)
		ids := make([]uuid.UUID, len(created))
		for i, c := range created {
			ids[i] = c.ID
		}
		require.NoError(t, store.SetRelations(ctx, postsName, post.ID, rel, ids))

		items, total, err := store.ListRelated(ctx, postsName, post.ID, rel, 2, 0, true, core.RowReach{All: true})
		require.NoError(t, err)
		require.Len(t, items, 2)
		require.Equal(t, 3, total, "the count the refusal below stands in for")

		refused := db.NewContentStore(refusedCount{DB: pool}, reg.Source())
		items, total, err = refused.ListRelated(ctx, postsName, post.ID, rel, 2, 0, true, core.RowReach{All: true})
		assert.Error(t, err, "a failed count must not answer total %d beside %d items", total, len(items))
		assert.Nil(t, items)
	})
}
