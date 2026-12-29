//go:build !mutest

package db_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/stretchr/testify/assert"
)

// Postgres stamps every row of one transaction with the same created_at, so a
// bulk create larger than a page leaves the list nothing but the tie breaker
// to order by. Without a unique one, offset pages can repeat some rows and
// skip others.
//
// The red case depends on the plan. The test fixture builds no (tenant_id,
// created_at) index, so Postgres reads the table in full and sorts it. That
// sort keeps the scan order for ties until a page's offset plus limit is under
// half the rows, where it switches to a bounded heap sort that does not. The
// table holds five pages rather than two and a bit so that a later page meets
// that condition.
const orderTotal, orderPage = 1000, 200

func TestContentStore_ListPagesEachEntryOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, name := range []string{"postgres", "mysql", "mssql"} {
		t.Run(name, func(t *testing.T) {
			if !testdb.ShouldTest(name) {
				t.Skipf("CI_DIALECT != %s", name)
			}
			store, sc := statusFixture(t, name, false)
			ctx := context.Background()

			created, err := store.BulkInsert(ctx, sc.Name, titledRows(orderTotal))
			if err != nil {
				t.Fatalf("BulkInsert: %v", err)
			}
			assertPagedOnce(t, created, func(offset int) ([]*domain.Content, error) {
				return store.List(ctx, sc.Name, orderPage, offset, nil)
			})
		})
	}
}

// A many_to_many relation pages its targets the same way, and targets written
// by one bulk create tie on created_at the same way.
func TestContentStore_ListRelatedPagesEachEntryOnce(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		reg := newTestRegistry(t, pool)
		rel := domain.SchemaField{Name: "tags", FieldType: "relation", RelationType: domain.RelManyToMany, RelationTo: "order_tags"}
		for _, sc := range []*domain.Schema{
			{Name: "order_tags", Fields: []domain.SchemaField{{Name: "title", FieldType: "text"}}},
			{Name: "order_posts", Fields: []domain.SchemaField{{Name: "title", FieldType: "text"}, rel}},
		} {
			if err := reg.Upsert(ctx, sc); err != nil {
				t.Fatalf("upsert schema %s: %v", sc.Name, err)
			}
			name := sc.Name
			t.Cleanup(func() { _ = reg.Delete(ctx, name) })
		}
		store := db.NewContentStore(pool, reg.Source())

		created, err := store.BulkInsert(ctx, "order_tags", titledRows(orderTotal))
		if err != nil {
			t.Fatalf("BulkInsert: %v", err)
		}
		post, err := store.Insert(ctx, "order_posts", map[string]any{"title": "t"})
		if err != nil {
			t.Fatalf("Insert post: %v", err)
		}
		ids := make([]uuid.UUID, len(created))
		for i, c := range created {
			ids[i] = c.ID
		}
		if err := store.SetRelations(ctx, "order_posts", post.ID, rel, ids); err != nil {
			t.Fatalf("SetRelations: %v", err)
		}
		assertPagedOnce(t, created, func(offset int) ([]*domain.Content, error) {
			items, _, err := store.ListRelated(ctx, "order_posts", post.ID, rel, orderPage, offset, true, core.RowReach{All: true})
			return items, err
		})
	})
}

func titledRows(n int) []map[string]any {
	rows := make([]map[string]any, n)
	for i := range rows {
		rows[i] = map[string]any{"title": "t"}
	}
	return rows
}

func assertPagedOnce(t *testing.T, created []*domain.Content, page func(offset int) ([]*domain.Content, error)) {
	t.Helper()
	seen := make(map[uuid.UUID]int, len(created))
	for offset := 0; offset < len(created); offset += orderPage {
		got, err := page(offset)
		if err != nil {
			t.Fatalf("page at offset %d: %v", offset, err)
		}
		for _, c := range got {
			seen[c.ID]++
		}
	}
	var repeated, missing int
	for _, c := range created {
		switch n := seen[c.ID]; {
		case n == 0:
			missing++
		case n > 1:
			repeated++
		}
	}
	if repeated > 0 || missing > 0 || len(seen) != len(created) {
		t.Fatalf("paging %d entries by %d: %d distinct listed, %d repeated, %d missing",
			len(created), orderPage, len(seen), repeated, missing)
	}
}

// A list sorted by a nullable field answers the order the database gives for
// nulls last, then the value, then the id, all in the sort's direction. That
// order is written here as SQL and read back on each dialect, so the store is
// held to it whatever statement it sends. Every offset page and every cursor
// page is checked, so each page boundary falls once across the step from the
// last value to the first null, across ties and inside the nulls. A field
// with an index and one without are each sorted, because the store reads
// them with different statements.
func TestContentStore_SortedListKeepsNullsLastOnEveryPage(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := tenant.WithID(context.Background(), "t1")
		reg := newTestRegistry(t, pool)
		sc := &domain.Schema{Name: "nulls_last_entries", Fields: []domain.SchemaField{
			{Name: "label", FieldType: "text"}, {Name: "kind", FieldType: "text"}, {Name: "score", FieldType: "integer"},
			{Name: "ranked", FieldType: "integer", Indexed: true}}}
		if err := reg.Upsert(ctx, sc); err != nil {
			t.Fatalf("upsert schema: %v", err)
		}
		t.Cleanup(func() { _ = reg.Delete(context.Background(), sc.Name) })
		store := db.NewContentStore(pool, reg.Source())

		// Four scores with many ties and a run of nulls, in two kinds, and a
		// second tenant whose rows no list may serve.
		rows := make([]map[string]any, 40)
		for i := range rows {
			var score any
			if i%4 != 0 {
				score = i % 3
			}
			rows[i] = map[string]any{"label": fmt.Sprintf("e%02d", i), "kind": []string{"a", "b"}[i%5/4], "score": score, "ranked": score}
		}
		if _, err := store.BulkInsert(ctx, sc.Name, rows); err != nil {
			t.Fatalf("BulkInsert: %v", err)
		}
		if _, err := store.BulkInsert(tenant.WithID(ctx, "t2"), sc.Name, rows[:8]); err != nil {
			t.Fatalf("BulkInsert t2: %v", err)
		}

		for _, sort := range []db.ListSort{{Column: "score"}, {Column: "score", Desc: true}, {Column: "ranked"}, {Column: "ranked", Desc: true}} {
			desc := sort.Desc
			for _, kind := range []string{"", "a"} {
				want := nullsLastLabels(t, pool, domain.TableName(sc.Name), kind, desc)
				var filters map[string]any
				if kind != "" {
					filters = map[string]any{"kind": kind}
				}
				for offset := range want {
					page, err := store.ListPage(ctx, sc.Name, db.ListQuery{Rows: core.RowReach{All: true}, Limit: 4, Offset: offset, Filters: filters, Sort: sort})
					if err != nil {
						t.Fatalf("ListPage %s at %d: %v", sort, offset, err)
					}
					assert.Equal(t, want[offset:min(offset+4, len(want))], labels(page), "%s kind %q at offset %d", sort, kind, offset)
				}
			}

			want := nullsLastLabels(t, pool, domain.TableName(sc.Name), "", desc)
			all, err := store.ListCursorSorted(ctx, sc.Name, "", len(want)+1, false, sort, core.RowReach{All: true})
			if err != nil {
				t.Fatalf("ListCursorSorted %s: %v", sort, err)
			}
			assert.Equal(t, want[:4], labels(all[:4]), "%s first cursor page", sort)
			for k, after := range all {
				page, err := store.ListCursorSorted(ctx, sc.Name, after.ID.String(), 4, false, sort, core.RowReach{All: true})
				if err != nil {
					t.Fatalf("ListCursorSorted %s after %d: %v", sort, k, err)
				}
				assert.Equal(t, want[k+1:min(k+5, len(want))], labels(page), "%s cursor after row %d", sort, k)
			}
		}
	})
}

// nullsLastLabels answers the labels of tenant t1's rows of table, of one kind
// when kind is set, in the order a sorted list answers.
func nullsLastLabels(t *testing.T, pool db.DB, table, kind string, desc bool) []string {
	t.Helper()
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	query := "SELECT label FROM " + table + " r WHERE r.tenant_id = $1 AND (r.kind = $2 OR $3 = 1)" +
		" ORDER BY CASE WHEN r.score IS NULL THEN 1 ELSE 0 END, r.score " + dir + ", r.id " + dir
	all := 0
	if kind == "" {
		all = 1
	}
	rows, err := pool.Query(context.Background(), query, "t1", kind, all)
	if err != nil {
		t.Fatalf("reference order: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			t.Fatalf("scan label: %v", err)
		}
		out = append(out, label)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reference rows: %v", err)
	}
	return out
}

func labels(items []*domain.Content) []string {
	out := make([]string, len(items))
	for i, c := range items {
		out[i], _ = c.Data["label"].(string)
	}
	return out
}
