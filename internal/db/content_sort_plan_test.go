//go:build !mutest

package db_test

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// lastQuery keeps the text and arguments of the last query it passes on.
type lastQuery struct {
	db.DB
	mu   sync.Mutex
	text string
	args []any
}

func (q *lastQuery) Query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q.mu.Lock()
	q.text, q.args = query, args
	q.mu.Unlock()
	return q.DB.Query(ctx, query, args...)
}

func (q *lastQuery) DatabaseName() string { return db.DatabaseNameOf(q.DB) }

// mssqlRunPlan runs the statement rec saw last once more on SQL Server and
// answers the plan it ran with, as XML with the pages each operator read. The
// server's own statistics keep nothing of a statement with RECOMPILE.
func mssqlRunPlan(t *testing.T, ctx context.Context, pool db.DB, rec *lastQuery) string {
	t.Helper()
	rows, err := pool.Query(ctx, "SET STATISTICS XML ON; "+rec.text, rec.args...)
	require.NoError(t, err)
	defer rows.Close()
	// The rows come first and the plan after them, in a result set of its own.
	for rows.Next() {
	}
	require.NoError(t, rows.Err())
	require.True(t, rows.NextResultSet(), "the statement answered no plan")
	require.True(t, rows.Next(), "the statement answered no plan")
	var plan string
	require.NoError(t, rows.Scan(&plan))
	require.Contains(t, plan, "<ShowPlanXML")
	return plan
}

// A sort on created_at reads the tenant index the schema engine gives every
// generated table, in either direction, so a page costs the rows it serves
// rather than a sort of the tenant's whole table. The public delivery list
// sorts on nothing else for that reason.
func TestContentStore_SortOnCreatedAtReadsTheTenantIndex(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("postgres") {
		t.Skip("CI_DIALECT != postgres")
	}
	pool := testdb.Postgres(t)
	ctx := tenant.WithID(context.Background(), "t1")
	reg := newTestRegistry(t, pool)
	sc := &domain.Schema{Name: "sort_plan_posts", WithCreatedAt: true, WithUpdatedAt: true,
		Fields: []domain.SchemaField{{Name: "day", FieldType: "date"}}}
	if err := reg.Upsert(ctx, sc); err != nil {
		t.Fatalf("upsert schema: %v", err)
	}
	t.Cleanup(func() { _ = reg.Delete(context.Background(), sc.Name) })
	table := domain.TableName(sc.Name)
	for _, stmt := range []string{
		// The index the schema engine creates on every generated table.
		`CREATE INDEX sort_plan_posts_tenant ON ` + table + ` (tenant_id, created_at)`,
		`INSERT INTO ` + table + ` (tenant_id, created_at, day)
		 SELECT CASE WHEN g % 10 = 0 THEN 't2' ELSE 't1' END, now() - g * interval '1 second', DATE '2026-01-01' + (g % 300)
		 FROM generate_series(1, 20000) g`,
		`ANALYZE ` + table,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	rec := &lastQuery{DB: pool}
	store := db.NewContentStore(rec, reg.Source())
	for _, desc := range []bool{false, true} {
		items, err := store.ListPage(ctx, sc.Name, db.ListQuery{Rows: core.RowReach{All: true}, Limit: 20, Offset: 40, Sort: db.ListSort{Column: "created_at", Desc: desc}})
		if err != nil {
			t.Fatalf("ListPage: %v", err)
		}
		if len(items) != 20 {
			t.Fatalf("ListPage served %d items, want 20", len(items))
		}
		rows, err := pool.Query(ctx, "EXPLAIN "+rec.text, rec.args...)
		if err != nil {
			t.Fatalf("EXPLAIN: %v", err)
		}
		var plan []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatalf("scan plan: %v", err)
			}
			plan = append(plan, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("plan rows: %v", err)
		}
		rows.Close()
		text := strings.Join(plan, "\n")
		if !strings.Contains(text, "sort_plan_posts_tenant") || strings.Contains(text, "Seq Scan") {
			t.Errorf("desc=%v: the sort does not read the tenant index:\n%s", desc, text)
		}
	}
}

// A sort on a field with an index reads that index, in either direction and
// under a filter, even though the field holds nulls that the list puts last.
// Ordered first by whether the value is null, the list could use no index,
// so it read every row the filter matched and sorted them all for one page.
func TestContentStore_SortOnAnIndexedFieldReadsItsIndex(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("postgres") {
		t.Skip("CI_DIALECT != postgres")
	}
	pool := testdb.Postgres(t)
	ctx := tenant.WithID(context.Background(), "t1")
	reg := newTestRegistry(t, pool)
	sc := &domain.Schema{Name: "sort_plan_articles", WithCreatedAt: true, WithUpdatedAt: true,
		Fields: []domain.SchemaField{{Name: "state", FieldType: "text"}, {Name: "published_at", FieldType: "datetime", Indexed: true}}}
	if err := reg.Upsert(ctx, sc); err != nil {
		t.Fatalf("upsert schema: %v", err)
	}
	t.Cleanup(func() { _ = reg.Delete(context.Background(), sc.Name) })
	table := domain.TableName(sc.Name)
	for _, stmt := range []string{
		`CREATE INDEX sort_plan_articles_published ON ` + table + ` (published_at)`,
		`INSERT INTO ` + table + ` (tenant_id, created_at, state, published_at)
		 SELECT CASE WHEN g % 10 = 0 THEN 't2' ELSE 't1' END, now(),
		        CASE WHEN g % 3 = 0 THEN 'draft' ELSE 'live' END,
		        CASE WHEN g % 50 = 0 THEN NULL ELSE now() - g * interval '1 minute' END
		 FROM generate_series(1, 20000) g`,
		`ANALYZE ` + table,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	rec := &lastQuery{DB: pool}
	store := db.NewContentStore(rec, reg.Source())
	for _, desc := range []bool{false, true} {
		items, err := store.ListPage(ctx, sc.Name, db.ListQuery{Rows: core.RowReach{All: true}, Limit: 25, Offset: 25,
			Filters: map[string]any{"state": "live"}, Sort: db.ListSort{Column: "published_at", Desc: desc}})
		if err != nil {
			t.Fatalf("ListPage: %v", err)
		}
		if len(items) != 25 {
			t.Fatalf("ListPage served %d items, want 25", len(items))
		}
		text := explain(t, pool, rec.text, rec.args)
		if !strings.Contains(text, "sort_plan_articles_published") || strings.Contains(text, "Seq Scan") {
			t.Errorf("desc=%v: the sort does not read the field's index:\n%s", desc, text)
		}
	}
}

// A sort on a field with no index reads the table once. Split into the rows
// with a value and the rows without, each half had no index to read through,
// so each read every row the filters matched.
func TestContentStore_SortOnAFieldWithNoIndexReadsTheTableOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("postgres") {
		t.Skip("CI_DIALECT != postgres")
	}
	pool := testdb.Postgres(t)
	ctx := tenant.WithID(context.Background(), "t1")
	reg := newTestRegistry(t, pool)
	sc := &domain.Schema{Name: "sort_plan_unindexed", WithCreatedAt: true, WithUpdatedAt: true,
		Fields: []domain.SchemaField{{Name: "state", FieldType: "text"}, {Name: "views", FieldType: "integer"}}}
	if err := reg.Upsert(ctx, sc); err != nil {
		t.Fatalf("upsert schema: %v", err)
	}
	t.Cleanup(func() { _ = reg.Delete(context.Background(), sc.Name) })
	table := domain.TableName(sc.Name)
	for _, stmt := range []string{
		`INSERT INTO ` + table + ` (tenant_id, created_at, state, views)
		 SELECT CASE WHEN g % 10 = 0 THEN 't2' ELSE 't1' END, now(),
		        CASE WHEN g % 3 = 0 THEN 'draft' ELSE 'live' END,
		        CASE WHEN g % 50 = 0 THEN NULL ELSE g % 1000 END
		 FROM generate_series(1, 20000) g`,
		`ANALYZE ` + table,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	rec := &lastQuery{DB: pool}
	store := db.NewContentStore(rec, reg.Source())
	for _, desc := range []bool{false, true} {
		items, err := store.ListPage(ctx, sc.Name, db.ListQuery{Rows: core.RowReach{All: true}, Limit: 25, Offset: 25,
			Filters: map[string]any{"state": "live"}, Sort: db.ListSort{Column: "views", Desc: desc}})
		if err != nil {
			t.Fatalf("ListPage: %v", err)
		}
		if len(items) != 25 {
			t.Fatalf("ListPage served %d items, want 25", len(items))
		}
		text := explain(t, pool, rec.text, rec.args)
		if strings.Count(text, "Seq Scan") != 1 || strings.Contains(text, "Append") {
			t.Errorf("desc=%v: the sort does not read the table once:\n%s", desc, text)
		}
	}
}

// explain answers the plan Postgres picks for query, one line per node.
func explain(t *testing.T, pool db.DB, query string, args []any) string {
	t.Helper()
	rows, err := pool.Query(context.Background(), "EXPLAIN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan = append(plan, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	return strings.Join(plan, "\n")
}

// A deep page of a sorted list on MySQL sorts the keys of the rows before it,
// not the rows, and sorts no more rows than the list holds, whether the
// schema marks the field indexed or not. The marked field takes the reads of
// a field with an index, though this schema engine builds an index only for a
// unique field, so MySQL sorts it as it sorts the unmarked one. MySQL copies and sorts whatever a derived table
// selects, so when the list read whole rows into one a page at offset N wrote
// N rows, bodies included, to an internal table, and past tmp_table_size that
// table went to disk. Merged from two halves by an outer ORDER BY, the keys
// were copied into a union and sorted a second time. The connection's limit
// is lowered so a small table crosses it.
func TestContentStore_DeepSortedPageKeepsItsTemporaryTablesInMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mysql") {
		t.Skip("CI_DIALECT != mysql")
	}
	pool, dsn := testdb.MySQLWithDSN(t)
	ctx := tenant.WithID(context.Background(), "t1")
	reg := newTestRegistry(t, pool)
	sc := &domain.Schema{Name: "deep_sort_articles", WithCreatedAt: true, WithUpdatedAt: true,
		Fields: []domain.SchemaField{{Name: "body", FieldType: "text"}, {Name: "score", FieldType: "integer"},
			{Name: "weight", FieldType: "integer", Indexed: true}}}
	if err := reg.Upsert(ctx, sc); err != nil {
		t.Fatalf("upsert schema: %v", err)
	}
	t.Cleanup(func() { _ = reg.Delete(context.Background(), sc.Name) })
	table := domain.TableName(sc.Name)
	if _, err := pool.Exec(ctx, `INSERT INTO `+table+` (id, tenant_id, created_at, body, score, weight)
		WITH RECURSIVE a(n) AS (SELECT 0 UNION ALL SELECT n + 1 FROM a WHERE n < 59),
		     b(n) AS (SELECT 0 UNION ALL SELECT n + 1 FROM b WHERE n < 49)
		SELECT UUID(), 't1', NOW(), REPEAT('x', 2000), CASE WHEN (a.n * 50 + b.n) % 10 = 0 THEN NULL ELSE (a.n * 50 + b.n) % 97 END,
		       CASE WHEN (a.n * 50 + b.n) % 10 = 0 THEN NULL ELSE (a.n * 50 + b.n) % 89 END
		FROM a CROSS JOIN b`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// One connection, so the limit and the counters are the session's.
	one, err := db.Connect(ctx, dsn, 1)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = one.Close() })
	if _, err := one.Exec(ctx, "SET SESSION tmp_table_size = 131072"); err != nil {
		t.Fatalf("set tmp_table_size: %v", err)
	}
	status := func(name string) int {
		t.Helper()
		row, err := one.QueryRow(ctx, "SELECT VARIABLE_VALUE FROM performance_schema.session_status WHERE VARIABLE_NAME = $1", name)
		if err != nil {
			t.Fatalf("read status: %v", err)
		}
		var n int
		if err := row.Scan(&n); err != nil {
			t.Fatalf("scan status: %v", err)
		}
		return n
	}

	store := db.NewContentStore(one, reg.Source())
	for _, sort := range []db.ListSort{{Column: "score"}, {Column: "score", Desc: true}, {Column: "weight"}, {Column: "weight", Desc: true}} {
		disk, sorted := status("Created_tmp_disk_tables"), status("Sort_rows")
		items, err := store.ListPage(ctx, sc.Name, db.ListQuery{Rows: core.RowReach{All: true}, Limit: 25, Offset: 2500, Sort: sort})
		if err != nil {
			t.Fatalf("ListPage %s: %v", sort, err)
		}
		if len(items) != 25 {
			t.Fatalf("ListPage %s served %d items, want 25", sort, len(items))
		}
		if n := status("Created_tmp_disk_tables") - disk; n != 0 {
			t.Errorf("%s: the page wrote %d temporary tables to disk", sort, n)
		}
		if n := status("Sort_rows") - sorted; n > 3000 {
			t.Errorf("%s: the page sorted %d rows of a list of 3000", sort, n)
		}
	}
}
