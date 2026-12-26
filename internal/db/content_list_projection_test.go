//go:build !mutest

package db_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/db/dialect"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/stretchr/testify/assert"
)

// A page deep in a list builds the JSON of the rows it returns and of no
// other. Projected before the offset, every skipped row cost a projection, so
// a page at offset N cost N of them. Postgres runs the projection as a
// subplan, and the plan counts how many times it ran.
func TestContentStore_ListPageProjectsOnlyTheRowsItReturns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("postgres") {
		t.Skip("CI_DIALECT != postgres")
	}
	pool := testdb.Postgres(t)
	ctx := tenant.WithID(context.Background(), "t1")
	reg := newTestRegistry(t, pool)
	sc := &domain.Schema{Name: "projection_count_entries", WithCreatedAt: true, WithUpdatedAt: true,
		Fields: []domain.SchemaField{{Name: "label", FieldType: "text"}, {Name: "kind", FieldType: "text"}, {Name: "score", FieldType: "integer"}}}
	if err := reg.Upsert(ctx, sc); err != nil {
		t.Fatalf("upsert schema: %v", err)
	}
	t.Cleanup(func() { _ = reg.Delete(context.Background(), sc.Name) })
	table := domain.TableName(sc.Name)
	for _, stmt := range []string{
		`INSERT INTO ` + table + ` (tenant_id, created_at, label, kind, score)
		 SELECT 't1', now() - g * interval '1 second', 'e' || g, CASE WHEN g % 2 = 0 THEN 'a' ELSE 'b' END,
		        CASE WHEN g % 7 = 0 THEN NULL ELSE g % 13 END
		 FROM generate_series(1, 3000) g`,
		`ANALYZE ` + table,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	rec := &lastQuery{DB: pool}
	store := db.NewContentStore(rec, reg.Source())
	const limit, offset = 10, 1200
	for _, q := range []db.ListQuery{
		{},
		{Sort: db.ListSort{Column: "created_at"}},
		{Sort: db.ListSort{Column: "score", Desc: true}},
		{Filters: map[string]any{"kind": "a"}, Sort: db.ListSort{Column: "score"}},
	} {
		q.Limit, q.Offset, q.Rows = limit, offset, core.RowReach{All: true}
		items, err := store.ListPage(ctx, sc.Name, q)
		if err != nil {
			t.Fatalf("ListPage %s: %v", q.Sort, err)
		}
		if len(items) != limit {
			t.Fatalf("ListPage %s served %d items, want %d", q.Sort, len(items), limit)
		}
		var out []byte
		row, err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+rec.text, rec.args...)
		if err != nil {
			t.Fatalf("EXPLAIN: %v", err)
		}
		if err := row.Scan(&out); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		var plans []struct {
			Plan planNode `json:"Plan"`
		}
		if err := json.Unmarshal(out, &plans); err != nil || len(plans) != 1 {
			t.Fatalf("decode plan: %v\n%s", err, out)
		}
		runs := plans[0].Plan.subplanLoops()
		if runs == 0 || runs > limit {
			t.Errorf("sort %q filters %v: the projection ran %d times for a page of %d at offset %d", q.Sort, q.Filters, runs, limit, offset)
		}
	}
}

// planNode is the part of a Postgres JSON plan that counts subplan runs.
type planNode struct {
	Relationship string     `json:"Parent Relationship"`
	Loops        int        `json:"Actual Loops"`
	Plans        []planNode `json:"Plans"`
}

// subplanLoops answers the most times any subplan under n ran.
func (n planNode) subplanLoops() int {
	most := 0
	if n.Relationship == "SubPlan" {
		most = n.Loops
	}
	for _, c := range n.Plans {
		most = max(most, c.subplanLoops())
	}
	return most
}

// Every page answers the rows and the order the list answered when it
// projected each row in one statement: that statement is written here as SQL
// and read back on each dialect. The rows tie on both timestamps and on the
// score, hold nulls, and include soft-deleted rows, drafts and a second
// tenant, none of which a page may serve.
func TestContentStore_ListPageKeepsTheOffsetStatementOrder(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := tenant.WithID(context.Background(), "t1")
		reg := newTestRegistry(t, pool)
		sc := &domain.Schema{Name: "projection_order_entries", WithSoftDelete: true, WithDraftPublish: true,
			Fields: []domain.SchemaField{{Name: "label", FieldType: "text"}, {Name: "kind", FieldType: "text"}, {Name: "score", FieldType: "integer"}}}
		if err := reg.Upsert(ctx, sc); err != nil {
			t.Fatalf("upsert schema: %v", err)
		}
		t.Cleanup(func() { _ = reg.Delete(context.Background(), sc.Name) })
		store := db.NewContentStore(pool, reg.Source())
		table := domain.TableName(sc.Name)

		rows := make([]map[string]any, 60)
		for i := range rows {
			var score any
			if i%5 != 0 {
				score = i % 4
			}
			rows[i] = map[string]any{"label": fmt.Sprintf("e%02d", i), "kind": []string{"a", "b", "a"}[i%3], "score": score}
		}
		if _, err := store.BulkInsert(ctx, sc.Name, rows); err != nil {
			t.Fatalf("BulkInsert: %v", err)
		}
		if _, err := store.BulkInsert(tenant.WithID(ctx, "t2"), sc.Name, rows[:8]); err != nil {
			t.Fatalf("BulkInsert t2: %v", err)
		}
		for _, stmt := range []string{
			"UPDATE " + table + " SET deleted_at = created_at WHERE label IN ('e03', 'e17', 'e34', 'e50')",
			"UPDATE " + table + " SET _status = 'draft' WHERE label IN ('e02', 'e21', 'e40', 'e55')",
		} {
			if _, err := pool.Exec(ctx, stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}

		nullsLast := func(dir string) string {
			return "CASE WHEN r.score IS NULL THEN 1 ELSE 0 END, r.score " + dir + ", r.id " + dir
		}
		sorts := []struct {
			sort  db.ListSort
			order string
		}{
			{db.ListSort{}, "r.created_at DESC, r.id DESC"},
			{db.ListSort{Column: "created_at"}, "r.created_at ASC, r.id ASC"},
			{db.ListSort{Column: "updated_at", Desc: true}, "r.updated_at DESC, r.id DESC"},
			{db.ListSort{Column: "score"}, nullsLast("ASC")},
			{db.ListSort{Column: "score", Desc: true}, nullsLast("DESC")},
		}
		narrows := []struct {
			name  string
			query db.ListQuery
			where string
		}{
			{"all", db.ListQuery{}, ""},
			{"filter", db.ListQuery{Filters: map[string]any{"kind": "a"}}, " AND r.kind = 'a'"},
			{"range", db.ListQuery{Ranges: map[string]db.ListRange{"score": {GTE: 1}}}, " AND r.score >= 1"},
			{"condition", db.ListQuery{Conditions: []db.ListCondition{{Column: "kind", Op: db.OpNotEqual, Values: []any{"b"}}}}, " AND r.kind <> 'b'"},
		}
		const limit = 6
		for _, s := range sorts {
			for _, n := range narrows {
				total := len(offsetStatementLabels(t, pool, table, n.where, s.order, 1000, 0))
				if total == 0 {
					t.Fatalf("%s %s: the reference serves no rows", s.sort, n.name)
				}
				for _, offset := range []int{0, 1, 7, 13, 29, total - 1, total, total + 5} {
					q := n.query
					q.Limit, q.Offset, q.Sort, q.Rows = limit, offset, s.sort, core.RowReach{All: true}
					page, err := store.ListPage(ctx, sc.Name, q)
					if err != nil {
						t.Fatalf("ListPage %s %s at %d: %v", s.sort, n.name, offset, err)
					}
					want := offsetStatementLabels(t, pool, table, n.where, s.order, limit, offset)
					assert.Equal(t, want, labels(page), "sort %q, %s, offset %d", s.sort, n.name, offset)
				}
			}
		}
	})
}

// offsetStatementLabels answers the labels of one page of tenant t1's visible
// rows of table, narrowed by where and in order, read the way the list read
// them before it chose the page first.
func offsetStatementLabels(t *testing.T, pool db.DB, table, where, order string, limit, offset int) []string {
	t.Helper()
	query := "SELECT r.label FROM " + table + " r WHERE r.tenant_id = $1 AND r.deleted_at IS NULL" +
		" AND (r._status = 'published' OR r._status IS NULL)" + where +
		" ORDER BY " + order + " " + dialect.LimitOffsetPlaceholders(dialect.Must(pool.Engine()), 2, 3)
	rows, err := pool.Query(context.Background(), query, "t1", limit, offset)
	if err != nil {
		t.Fatalf("reference page: %v", err)
	}
	defer rows.Close()
	out := []string{}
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
