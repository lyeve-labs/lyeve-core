//go:build !mutest

package db_test

import (
	"context"
	"fmt"
	"math/bits"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// bulkRows is n items for the bulk_rows type, every one with the same fields.
func bulkRows(n int) []map[string]any {
	items := make([]map[string]any, n)
	for i := range items {
		items[i] = map[string]any{"title": fmt.Sprintf("row %d", i), "rank": i, "live": i%2 == 0}
	}
	return items
}

// A batch went to the database one INSERT and one read-back SELECT per row,
// so a 500-row batch spent seconds in round trips and pushed SQL Server
// close to the server's write timeout. The rows of a batch go out in
// multi-row statements of a power of two each, and a dialect without
// RETURNING reads each statement's rows back in one SELECT.
func TestContentStore_BulkInsertStatementsDoNotGrowPerRow_AllDialects(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		schemas := newTestRegistry(t, pool)
		require.NoError(t, schemas.Upsert(ctx, &domain.Schema{
			Name: "bulk_rows",
			Fields: []domain.SchemaField{
				{Name: "title", FieldType: "text"},
				{Name: "rank", FieldType: "integer"},
				{Name: "live", FieldType: "boolean"},
			},
		}))
		counter := &countingDB{DB: pool}
		store := db.NewContentStore(counter, schemas.Source())
		_, err := store.BulkInsert(ctx, "bulk_rows", bulkRows(1))
		require.NoError(t, err)

		const n = 500
		counter.reset()
		rows, err := store.BulkInsert(ctx, "bulk_rows", bulkRows(n))
		require.NoError(t, err)
		require.Len(t, rows, n)
		for i, row := range rows {
			require.Equal(t, fmt.Sprintf("row %d", i), row.Data["title"], "the rows come back in the order they were sent")
		}
		statements := counter.queryCalls + counter.queryRowCalls + counter.execCalls
		t.Logf("%d rows: %d statements", n, statements)

		// An INSERT carries at least 64 rows, except for the remainder,
		// which takes one per power of two. A dialect with no RETURNING reads
		// each INSERT's rows back in one SELECT.
		inserts := n/64 + bits.Len(63)
		assert.LessOrEqual(t, statements, 2*inserts,
			"a batch must not cost a statement per row")
	})
}

// One row the database refuses rolls the whole batch back, the rows of the
// statements before it included.
func TestContentStore_BulkInsertRefusedRowRollsBackTheBatch_AllDialects(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		schemas := newTestRegistry(t, pool)
		require.NoError(t, schemas.Upsert(ctx, &domain.Schema{
			Name:   "bulk_unique",
			Fields: []domain.SchemaField{{Name: "code", FieldType: "text", Unique: true}},
		}))
		store := db.NewContentStore(pool, schemas.Source())
		_, err := store.Insert(ctx, "bulk_unique", map[string]any{"code": "taken"})
		require.NoError(t, err)

		items := make([]map[string]any, 300)
		for i := range items {
			items[i] = map[string]any{"code": fmt.Sprintf("code %d", i)}
		}
		items[299]["code"] = "taken"
		_, err = store.BulkInsert(ctx, "bulk_unique", items)
		require.Error(t, err, "the duplicate in the last statement refuses the batch")

		var n int
		row, err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+domain.TableName("bulk_unique"))
		require.NoError(t, err)
		require.NoError(t, row.Scan(&n))
		assert.Equal(t, 1, n, "no row of the refused batch is stored")
	})
}

// SQL Server caches one plan per statement text and parameter declaration.
// A statement per batch size, a string declared by its own length, or a null
// declared apart from the values of its column would compile a plan for
// nearly every batch and push other queries' plans out of the cache. The
// text fields carry no null here: the driver declares a null string apart
// from the others, and nothing in the statement can change that.
func TestContentStore_BulkInsertMSSQLPlansAreBounded(t *testing.T) {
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
		Name: "bulk_plans",
		Fields: []domain.SchemaField{
			{Name: "title", FieldType: "text"},
			{Name: "body", FieldType: "text"},
			{Name: "rank", FieldType: "integer"},
			{Name: "score", FieldType: "number"},
			{Name: "live", FieldType: "boolean"},
			{Name: "at", FieldType: "datetime"},
		},
	}))
	store := db.NewContentStore(pool, schemas.Source())
	for batch := 1; batch <= 40; batch++ {
		// 37 is coprime with 200, so the 40 batches have 40 sizes between 1
		// and 200, and the value lengths move with every row. Each field
		// that is not text is null on its own cycle, so the nulls land in
		// other positions in every statement.
		items := make([]map[string]any, 1+(batch*37)%200)
		for i := range items {
			row := batch + i
			items[i] = map[string]any{
				"title": "plan-" + strings.Repeat("t", (batch*7+i)%300),
				"body":  strings.Repeat("b", (batch*11+i)%90),
				"rank":  nullEvery(row, 4, i),
				"score": nullEvery(row, 7, float64(i)/4),
				"live":  nullEvery(row, 6, i%2 == 0),
				"at":    nullEvery(row, 8, "2026-12-25T06:00:00Z"),
			}
		}
		_, err := store.BulkInsert(ctx, "bulk_plans", items)
		require.NoError(t, err)
	}

	plans := func(pattern string) int {
		t.Helper()
		row, err := pool.QueryRow(ctx, `SELECT COUNT(*)
			FROM sys.dm_exec_cached_plans cp
			CROSS APPLY sys.dm_exec_sql_text(cp.plan_handle) st
			CROSS APPLY sys.dm_exec_plan_attributes(cp.plan_handle) pa
			WHERE pa.attribute = 'dbid' AND CAST(pa.value AS INT) = DB_ID()
			AND st.text LIKE $1`, pattern)
		require.NoError(t, err)
		var n int
		require.NoError(t, row.Scan(&n))
		return n
	}
	inserts := plans("%INSERT INTO%bulk_plans%")
	reads := plans("%FROM%bulk_plans%WHERE tenant_id = @p1 AND id IN%")
	t.Logf("cached plans after 40 batches: insert %d, read-back %d", inserts, reads)
	// A zero would mean the filter matched nothing, not that the plans were
	// bounded.
	require.Positive(t, inserts)
	require.Positive(t, reads)
	// One plan per power of two from 1 to 128 rows.
	assert.LessOrEqual(t, inserts, 8, "the insert must compile a bounded number of plans")
	assert.LessOrEqual(t, reads, 8, "the read-back must compile a bounded number of plans")
}

// nullEvery is nil on every nth row and v otherwise.
func nullEvery(row, n int, v any) any {
	if row%n == 0 {
		return nil
	}
	return v
}

// The read-back runs on a table every tenant with a type of that name
// shares. A plan compiled while the table was small scans it, or seeks the
// tenant index and looks up each row, and the hint that keeps the plan when
// the statistics move would keep either as the table grows. The table here gets the product's tenant index, which the
// supplied engine does not build, so the plan has the choices it has in an
// install.
func TestContentStore_BulkInsertMSSQLReadBackSeeks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mssql") {
		t.Skip("CI_DIALECT != mssql")
	}
	pool := testdb.MSSQL(t)
	ctx := tenant.WithID(context.Background(), "t1")
	schemas := newTestRegistry(t, pool)
	require.NoError(t, schemas.Upsert(ctx, &domain.Schema{
		Name:   "bulk_seek",
		Fields: []domain.SchemaField{{Name: "title", FieldType: "text"}},
	}))
	table := domain.TableName("bulk_seek")
	for _, ddl := range []string{
		"ALTER TABLE " + table + " ALTER COLUMN tenant_id NVARCHAR(64) NOT NULL",
		"CREATE INDEX ix_bulk_seek_tenant ON " + table + " (tenant_id, created_at)",
	} {
		_, err := pool.Exec(ctx, ddl)
		require.NoError(t, err, ddl)
	}
	store := db.NewContentStore(pool, schemas.Source())
	_, err := store.BulkInsert(ctx, "bulk_seek", bulkTitles(128))
	require.NoError(t, err)

	row, err := pool.QueryRow(ctx, `SELECT CAST(qp.query_plan AS NVARCHAR(MAX))
		FROM sys.dm_exec_cached_plans cp
		CROSS APPLY sys.dm_exec_sql_text(cp.plan_handle) st
		CROSS APPLY sys.dm_exec_query_plan(cp.plan_handle) qp
		CROSS APPLY sys.dm_exec_plan_attributes(cp.plan_handle) pa
		WHERE st.text LIKE $1 AND pa.attribute = 'dbid' AND CAST(pa.value AS INT) = DB_ID()`,
		"%FROM%bulk_seek%WHERE tenant_id = @p1 AND id IN%")
	require.NoError(t, err)
	var plan string
	require.NoError(t, row.Scan(&plan), "the read-back plan is cached")
	var ops []string
	for _, m := range regexp.MustCompile(`PhysicalOp="([^"]+)"`).FindAllStringSubmatch(plan, -1) {
		ops = append(ops, m[1])
	}
	t.Logf("read-back plan operators: %v", ops)
	assert.Contains(t, ops, "Clustered Index Seek", "the read-back must seek the primary key")
	for _, op := range []string{"Clustered Index Scan", "Index Scan", "Table Scan", "Index Seek", "Key Lookup"} {
		assert.NotContains(t, ops, op, "the read-back must neither scan nor go through another index")
	}
}

// bulkTitles is n items that set only a title.
func bulkTitles(n int) []map[string]any {
	items := make([]map[string]any, n)
	for i := range items {
		items[i] = map[string]any{"title": fmt.Sprintf("title %d", i)}
	}
	return items
}
