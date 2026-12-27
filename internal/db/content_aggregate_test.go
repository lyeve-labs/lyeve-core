//go:build !mutest

package db_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/cache"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

var allRows = core.RowReach{All: true}

// tallySchemas creates tally_places and tally_items, whose rows have owners,
// drafts and a trash, and three fields a count groups by.
func tallySchemas(t *testing.T, ctx context.Context, pool db.DB) *testRegistry {
	t.Helper()
	reg := newTestRegistry(t, pool)
	require.NoError(t, reg.Upsert(ctx, &domain.Schema{Name: "tally_places", WithOwner: true,
		Fields: []domain.SchemaField{{Name: "name", FieldType: "text"}}}))
	require.NoError(t, reg.Upsert(ctx, &domain.Schema{Name: "tally_items", WithOwner: true, WithSoftDelete: true, WithDraftPublish: true,
		Fields: []domain.SchemaField{
			{Name: "name", FieldType: "text"},
			{Name: "size", FieldType: "integer"},
			{Name: "state", FieldType: "text", Options: []string{"open", "Open", "open ", "café", "cafe"}},
			{Name: "active", FieldType: "boolean"},
			{Name: "place", FieldType: "relation", RelationTo: "tally_places", RelationType: core.RelBelongsTo},
		}}))
	return reg
}

func TestContentStore_AggregateCountsEachValue(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := tenant.WithID(context.Background(), "t1")
		store := db.NewContentStore(pool, tallySchemas(t, ctx, pool).Source())
		add := func(ctx context.Context, schema string, data map[string]any) uuid.UUID {
			t.Helper()
			c, err := store.Insert(ctx, schema, data)
			require.NoError(t, err)
			return c.ID
		}
		// The two ids order one way as text and the other way as a SQL Server
		// UNIQUEIDENTIFIER, which compares the last bytes first.
		here, there := uuid.MustParse("0a000000-0000-4000-8000-000000000002"), uuid.MustParse("0b000000-0000-4000-8000-000000000001")
		for _, id := range []uuid.UUID{here, there} {
			_, err := store.InsertWithID(ctx, "tally_places", id, map[string]any{"name": "p"})
			require.NoError(t, err)
		}
		for i, row := range []map[string]any{
			{"state": "open", "active": true, "place": here},
			{"state": "open", "active": true, "place": here},
			{"state": "Open", "active": false, "place": there},
			{"state": "Open", "active": false, "place": there},
			{"state": "open ", "active": true},
			{"state": "café"},
			{"state": "cafe"},
			{"state": "", "active": false},
			{},
		} {
			row["size"], row["_status"] = i, "published"
			add(ctx, "tally_items", row)
		}
		gone := add(ctx, "tally_items", map[string]any{"state": "open", "active": true, "place": here, "_status": "published"})
		require.NoError(t, store.Delete(ctx, "tally_items", gone))
		add(ctx, "tally_items", map[string]any{"state": "open", "active": true, "place": here, "_status": "draft"})
		add(tenant.WithID(ctx, "t2"), "tally_items", map[string]any{"state": "open", "active": true, "_status": "published"})

		places := []db.ContentGroup{{Value: nil, Count: 5}, {Value: here.String(), Count: 2}, {Value: there.String(), Count: 2}}
		for _, tc := range []struct {
			groupBy string
			q       db.ListQuery
			count   int64
			groups  []db.ContentGroup
		}{
			{"", db.ListQuery{}, 9, []db.ContentGroup{}},
			{"state", db.ListQuery{}, 9, []db.ContentGroup{
				{Value: "Open", Count: 2}, {Value: "open", Count: 2}, {Value: nil, Count: 2},
				{Value: "cafe", Count: 1}, {Value: "café", Count: 1}, {Value: "open ", Count: 1},
			}},
			{"active", db.ListQuery{}, 9, []db.ContentGroup{
				{Value: false, Count: 3}, {Value: true, Count: 3}, {Value: nil, Count: 3},
			}},
			{"place_id", db.ListQuery{}, 9, places},
			{"place", db.ListQuery{}, 9, places},
			{"active", db.ListQuery{Filters: map[string]any{"_status": "draft"}}, 1, []db.ContentGroup{{Value: true, Count: 1}}},
			{"active", db.ListQuery{Ranges: map[string]db.ListRange{"size": {GTE: "100"}}}, 0, []db.ContentGroup{}},
			{"", db.ListQuery{Ranges: map[string]db.ListRange{"size": {GTE: "100"}}}, 0, []db.ContentGroup{}},
		} {
			tc.q.Rows = allRows
			got, err := store.Aggregate(ctx, "tally_items", tc.q, tc.groupBy)
			require.NoError(t, err, "%+v", tc)
			assert.Equal(t, &db.ContentCount{Count: tc.count, Groups: tc.groups}, got, "%+v", tc)
		}

		for _, field := range []string{"name", "size", "id", "created_at", "_status", "_owner", "_org", "tenant_id", "nothing", "state; DROP"} {
			_, err := store.Aggregate(ctx, "tally_items", db.ListQuery{Rows: allRows}, field)
			assert.ErrorIs(t, err, db.ErrNotGroupable, field)
		}
		_, err := store.Aggregate(ctx, "tally_items", db.ListQuery{Rows: allRows, Filters: map[string]any{"nothing": "x"}}, "")
		assert.ErrorIs(t, err, domain.ErrBadRequest, "an unknown filter")
		_, err = store.Aggregate(ctx, "tally_nothing", db.ListQuery{Rows: allRows}, "")
		assert.ErrorIs(t, err, domain.ErrNotFound, "an unknown type")
	})
}

// A count and the list of one query and one reach hold the same rows, as a
// whole and in each group.
func TestContentStore_AggregateCountsTheRowsTheListServes(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := tenant.WithID(context.Background(), "t1")
		store := db.NewContentStore(pool, tallySchemas(t, ctx, pool).Source())
		person, other := uuid.New(), uuid.New()
		places := map[uuid.UUID]uuid.UUID{}
		for _, tenantID := range []string{"t1", "t2"} {
			for _, owner := range []uuid.UUID{person, other} {
				as := db.WithWriter(tenant.WithID(ctx, tenantID), db.Writer{Owner: owner})
				place, err := store.Insert(as, "tally_places", map[string]any{"name": "p " + owner.String()})
				require.NoError(t, err)
				if tenantID == "t1" {
					places[owner] = place.ID
				}
				for i := range 6 {
					row := map[string]any{"name": fmt.Sprint(i), "size": i, "active": i%2 == 0, "_status": "published",
						"state": []string{"open", "Open"}[i%2]}
					if tenantID == "t1" && i > 0 {
						row["place"] = places[[]uuid.UUID{person, owner}[i%2]]
					}
					_, err := store.Insert(as, "tally_items", row)
					require.NoError(t, err)
				}
			}
		}

		reaches := map[string]core.RowReach{
			"all":    allRows,
			"none":   {},
			"own":    {Owner: person},
			"parent": {Parent: &core.ParentReach{Schema: "tally_places", Column: "place_id", Owner: person}},
			"both":   {Owner: person, Parent: &core.ParentReach{Schema: "tally_places", Column: "place_id", Owner: person}},
			"any parent": {Owner: person,
				Parent: &core.ParentReach{Schema: "tally_places", Column: "place_id", All: true}},
		}
		queries := map[string]db.ListQuery{
			"no filter": {},
			"equality":  {Filters: map[string]any{"active": "true"}},
			"range":     {Ranges: map[string]db.ListRange{"size": {GT: "1", LTE: "4"}}},
			"condition": {Conditions: []db.ListCondition{{Column: "name", Op: db.OpNotIn, Values: []any{"1", "2"}}}},
			"path": {
				Conditions: []db.ListCondition{{Column: "place.name", Op: db.OpEqual, Values: []any{"p " + person.String()}}},
				PathGate: func(context.Context, string) (func(string) bool, bool, core.RowReach, bool, error) {
					return func(string) bool { return false }, true, allRows, true, nil
				},
			},
		}
		seen := map[string]int64{}
		for reachName, reach := range reaches {
			for queryName, q := range queries {
				q.Rows, q.Limit = reach, 200
				listed, err := store.ListPage(ctx, "tally_items", q)
				require.NoError(t, err)
				for groupBy, column := range map[string]string{"": "", "state": "state", "active": "active", "place": "place_id"} {
					got, err := store.Aggregate(ctx, "tally_items", q, groupBy)
					require.NoError(t, err)
					name := reachName + ", " + queryName + ", by " + groupBy
					assert.Equal(t, int64(len(listed)), got.Count, name)
					want := map[any]int64{}
					if groupBy != "" {
						for _, item := range listed {
							want[item.Data[column]]++
						}
					}
					counted := map[any]int64{}
					for _, g := range got.Groups {
						counted[g.Value] = g.Count
					}
					assert.Equal(t, want, counted, name)
				}
				if queryName == "no filter" {
					seen[reachName] = int64(len(listed))
				}
			}
		}
		// The person wrote six rows. Seven are on their place, two of them
		// written by the other person. One of the other person's rows is on no
		// place.
		assert.Equal(t, map[string]int64{"all": 12, "none": 0, "own": 6, "parent": 7, "both": 8, "any parent": 11}, seen)
	})
}

func TestContentStore_AggregateSaysWhenGroupsAreLeftOut(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := tenant.WithID(context.Background(), "t1")
		store := db.NewContentStore(pool, tallySchemas(t, ctx, pool).Source())
		names := make([]map[string]any, core.MaxContentGroups+1)
		for i := range names {
			names[i] = map[string]any{"name": fmt.Sprint(i)}
		}
		places, err := store.BulkInsert(ctx, "tally_places", names)
		require.NoError(t, err)
		items := make([]map[string]any, 0, len(places)+1)
		for i, place := range places {
			items = append(items, map[string]any{"size": i, "place": place.ID, "_status": "published"})
		}
		// The last place holds two rows, so it leads whatever its key is.
		last := places[len(places)-1].ID
		items = append(items, map[string]any{"size": len(places), "place": last, "_status": "published"})
		_, err = store.BulkInsert(ctx, "tally_items", items)
		require.NoError(t, err)

		got, err := store.Aggregate(ctx, "tally_items", db.ListQuery{Rows: allRows}, "place")
		require.NoError(t, err)
		assert.True(t, got.More)
		assert.Equal(t, int64(core.MaxContentGroups+2), got.Count, "the count holds the rows of the groups left out")
		require.Len(t, got.Groups, core.MaxContentGroups)
		assert.Equal(t, db.ContentGroup{Value: last.String(), Count: 2}, got.Groups[0])
		assert.True(t, slices.IsSortedFunc(got.Groups[1:], func(a, b db.ContentGroup) int {
			return slices.Compare([]byte(a.Value.(string)), []byte(b.Value.(string)))
		}), "groups of one size follow their value")

		got, err = store.Aggregate(ctx, "tally_items", db.ListQuery{Rows: allRows,
			Ranges: map[string]db.ListRange{"size": {GTE: "1"}}}, "place")
		require.NoError(t, err)
		assert.False(t, got.More, "exactly the cap leaves nothing out")
		assert.Len(t, got.Groups, core.MaxContentGroups)
	})
}

// A store that caches its lists still counts what the table holds.
func TestContentStore_AggregateReadsPastTheListCache(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := tenant.WithID(context.Background(), "t1")
		schemas := tallySchemas(t, ctx, pool).Source()
		store := db.NewContentStoreWithCache(pool, schemas,
			cache.NewMemory[string, *domain.Content](100, 0), cache.NewMemory[string, []*domain.Content](100, 0))
		elsewhere := db.NewContentStore(pool, schemas)
		for want := range int64(3) {
			got, err := store.Aggregate(ctx, "tally_items", db.ListQuery{Rows: allRows}, "active")
			require.NoError(t, err)
			assert.Equal(t, want, got.Count)
			_, err = elsewhere.Insert(ctx, "tally_items", map[string]any{"active": true, "_status": "published"})
			require.NoError(t, err)
		}
	})
}
