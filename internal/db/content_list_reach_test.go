//go:build !mutest

package db_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A caller can reach a row of a child type because they wrote it and because
// its parent is theirs. Every list serves the two together, each row once.
func TestContentStore_ListServesOwnedRowsAndRowsOfOwnedParents(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := tenant.WithID(context.Background(), "t1")
		schemas := newTestRegistry(t, pool)
		require.NoError(t, schemas.Upsert(ctx, &domain.Schema{Name: "reach_tickets", WithOwner: true, WithSoftDelete: true,
			Fields: []domain.SchemaField{{Name: "title", FieldType: "text"}}}))
		require.NoError(t, schemas.Upsert(ctx, &domain.Schema{Name: "reach_messages", WithOwner: true, Fields: []domain.SchemaField{
			{Name: "body", FieldType: "text"},
			{Name: "ticket", FieldType: "relation", RelationTo: "reach_tickets", RelationType: core.RelBelongsTo}}}))
		rec := &lastQuery{DB: pool}
		store := db.NewContentStore(rec, schemas.Source())

		person, other := uuid.New(), uuid.New()
		add := func(ctx context.Context, owner uuid.UUID, schema string, data map[string]any) uuid.UUID {
			t.Helper()
			c, err := store.Insert(db.WithWriter(ctx, db.Writer{Owner: owner}), schema, data)
			require.NoError(t, err)
			return c.ID
		}
		ticket := func(owner uuid.UUID) uuid.UUID {
			return add(ctx, owner, "reach_tickets", map[string]any{"title": "t"})
		}
		message := func(owner, on uuid.UUID, body string) uuid.UUID {
			return add(ctx, owner, "reach_messages", map[string]any{"body": body, "ticket": on})
		}
		mine, theirs, gone := ticket(person), ticket(other), ticket(person)
		want := []uuid.UUID{
			message(other, mine, "an answer on my ticket"),
			message(person, mine, "my message on my ticket"),
			message(person, theirs, "my message on their ticket"),
			add(ctx, person, "reach_messages", map[string]any{"body": "my message on no ticket"}),
		}
		message(other, theirs, "their message on their ticket")
		message(other, gone, "an answer on my deleted ticket")
		require.NoError(t, store.Delete(ctx, "reach_tickets", gone))
		add(tenant.WithID(ctx, "t2"), person, "reach_messages", map[string]any{"body": "mine in another tenant"})

		reach := core.RowReach{Owner: person, Parent: &core.ParentReach{
			Schema: "reach_tickets", Column: "ticket_id", SoftDelete: true, Owner: person}}
		ids := func(items []*domain.Content, err error) []uuid.UUID {
			t.Helper()
			require.NoError(t, err)
			out := make([]uuid.UUID, len(items))
			for i, item := range items {
				out[i] = item.ID
			}
			return out
		}
		for _, sort := range []db.ListSort{{}, {Column: "created_at"}, {Column: "created_at", Desc: true}} {
			assert.ElementsMatch(t, want, ids(store.ListPage(ctx, "reach_messages",
				db.ListQuery{Rows: reach, Limit: 20, Sort: sort})), "page sorted by %+v", sort)
			var walked []uuid.UUID
			for cursor := ""; len(walked) < 10; {
				page := ids(store.ListCursorSorted(ctx, "reach_messages", cursor, 1, true, sort, reach))
				if len(page) == 0 {
					break
				}
				walked, cursor = append(walked, page...), page[0].String()
			}
			assert.ElementsMatch(t, want, walked, "cursor sorted by %+v", sort)
		}

		// A test of the two ways run against each row leaves the database no
		// index to start from, so the page read the whole type.
		if pool.Engine() != "postgres" {
			return
		}
		store.FlushCaches(ctx)
		ids(store.ListPage(ctx, "reach_messages", db.ListQuery{Rows: reach, Limit: 20}))
		rows, err := pool.Query(ctx, "EXPLAIN "+rec.text, rec.args...)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			assert.False(t, strings.Contains(line, "Filter:") && strings.Contains(line, "SubPlan"), "every row of the type is read: %s", line)
		}
		require.NoError(t, rows.Err())
	})
}
