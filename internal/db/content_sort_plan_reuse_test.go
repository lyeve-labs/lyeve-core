//go:build !mutest

package db_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A list or a count on SQL Server reads what its own filter value and tenant
// need, whichever value or tenant ran the same statement before it. The kept
// plan of a list that fills its page early walks an index in the list's order,
// so a value or a tenant with few rows read every row of the table through it.
// The kept plan of a value or a tenant with few rows looks each of its rows up
// by key, so one with many rows looked up every row of the table.
func TestContentStore_ListOnSQLServerKeepsNoPlanOfAnotherValue(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mssql") {
		t.Skip("CI_DIALECT != mssql")
	}
	pool := testdb.MSSQL(t)
	// The names are of one length, as "live" and "rare" are: a text of another
	// length binds another type, which gets a plan of its own.
	common, small := tenant.WithID(context.Background(), "common"), tenant.WithID(context.Background(), "little")
	reg := newTestRegistry(t, pool)
	sc := &domain.Schema{Name: "plan_reuse_posts", WithCreatedAt: true, WithUpdatedAt: true, Fields: []domain.SchemaField{
		{Name: "state", FieldType: "text", Indexed: true, Options: []string{"live", "rare"}}, {Name: "published_at", FieldType: "datetime", Indexed: true}}}
	for _, ctx := range []context.Context{common, small} {
		require.NoError(t, reg.Upsert(ctx, sc))
		t.Cleanup(func() { _ = reg.Delete(ctx, sc.Name) })
	}
	table := domain.TableName(sc.Name)
	for _, stmt := range []string{
		// The types an install gives the columns.
		`ALTER TABLE ` + table + ` ALTER COLUMN tenant_id NVARCHAR(64) NOT NULL`,
		`ALTER TABLE ` + table + ` ALTER COLUMN state NVARCHAR(255) NULL`,
		`CREATE INDEX plan_reuse_tenant ON ` + table + ` (tenant_id, created_at)`,
		`CREATE INDEX plan_reuse_state ON ` + table + ` (state)`,
		`CREATE INDEX plan_reuse_published ON ` + table + ` (published_at)`,
		`INSERT INTO ` + table + ` (id, tenant_id, created_at, state, published_at)
		 SELECT NEWID(), CASE WHEN n <= 12 THEN 'little' ELSE 'common' END, DATEADD(second, n, '2026-01-01'),
		        CASE WHEN n BETWEEN 13 AND 24 THEN 'rare' ELSE 'live' END, DATEADD(minute, n, '2020-01-01')
		 FROM (SELECT TOP 60000 ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) n FROM sys.all_columns a CROSS JOIN sys.all_columns b) q`,
		`UPDATE STATISTICS ` + table + ` WITH FULLSCAN`,
	} {
		_, err := pool.Exec(common, stmt)
		require.NoError(t, err, stmt)
	}
	// The rows the table's indexes have fetched by key, over every statement.
	lookups := func() int64 {
		t.Helper()
		row, err := pool.QueryRow(common, `SELECT SUM(singleton_lookup_count) FROM sys.dm_db_index_operational_stats(DB_ID(), OBJECT_ID($1), NULL, NULL)`, table)
		require.NoError(t, err)
		var n int64
		require.NoError(t, row.Scan(&n))
		return n
	}

	store := db.NewContentStore(pool, reg.Source())
	newest := db.ListSort{Column: "published_at", Desc: true}
	list := func(ctx context.Context, state string, sort db.ListSort) func() ([]*domain.Content, error) {
		q := db.ListQuery{Rows: core.RowReach{All: true}, Limit: 20, Sort: sort}
		if state != "" {
			q.Filters = map[string]any{"state": state}
		}
		return func() ([]*domain.Content, error) { return store.ListPage(ctx, sc.Name, q) }
	}
	cursor := func(ctx context.Context, sort db.ListSort) func() ([]*domain.Content, error) {
		return func() ([]*domain.Content, error) {
			return store.ListCursorSorted(ctx, sc.Name, "", 20, true, sort, core.RowReach{All: true})
		}
	}
	byID, created, updated := db.ListSort{}, db.ListSort{Column: "created_at"}, db.ListSort{Column: "updated_at", Desc: true}
	for _, tc := range []struct {
		name        string
		first, then func() ([]*domain.Content, error)
	}{
		{"a rare filter value after a common one", list(common, "live", newest), list(common, "rare", newest)},
		{"a small tenant after a large one", list(common, "", newest), list(small, "", newest)},
		{"a small tenant's cursor list after a large one's", cursor(common, newest), cursor(small, newest)},
		{"a rare filter value in the default order", list(common, "live", db.ListSort{}), list(common, "rare", db.ListSort{})},
		{"a rare filter value by created_at", list(common, "live", created), list(common, "rare", created)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, err := tc.first()
			require.NoError(t, err)
			require.Len(t, items, 20)
			before := lookups()
			items, err = tc.then()
			require.NoError(t, err)
			require.Len(t, items, 12)
			read := lookups() - before
			t.Logf("%d rows", read)
			require.Positive(t, read, "the counter saw no read")
			require.Less(t, read, int64(200), "the page read every row of the table")
		})
	}

	// The other way round, the kept plan of few rows looks up every row of many.
	// The plan each of these needs reads the table in order and looks up at
	// most the page's own rows.
	listed := func(read func() ([]*domain.Content, error)) func() (int, error) {
		return func() (int, error) {
			items, err := read()
			return len(items), err
		}
	}
	counted := func(ctx context.Context, state, groupBy string) func() (int, error) {
		q := db.ListQuery{Rows: core.RowReach{All: true}}
		if state != "" {
			q.Filters = map[string]any{"state": state}
		}
		return func() (int, error) {
			out, err := store.Aggregate(ctx, sc.Name, q, groupBy)
			if err != nil {
				return 0, err
			}
			return int(out.Count), nil
		}
	}
	for _, tc := range []struct {
		name        string
		first, then func() (int, error)
		few, many   int
	}{
		{"a large tenant's id-order list after a small one's", listed(cursor(small, byID)), listed(cursor(common, byID)), 12, 20},
		{"a large tenant by updated_at after a small one", listed(list(small, "", updated)), listed(list(common, "", updated)), 12, 20},
		{"a count of a common value after a rare one", counted(common, "rare", ""), counted(common, "live", ""), 12, 59976},
		{"a large tenant's groups after a small one's", counted(small, "", "state"), counted(common, "", "state"), 12, 59988},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := lookups()
			n, err := tc.first()
			require.NoError(t, err)
			require.Equal(t, tc.few, n)
			before := lookups()
			require.GreaterOrEqual(t, before-start, int64(tc.few), "the first statement looked up no row, so its plan proves nothing")
			n, err = tc.then()
			require.NoError(t, err)
			require.Equal(t, tc.many, n)
			read := lookups() - before
			t.Logf("%d rows", read)
			require.GreaterOrEqual(t, read, int64(0), "the counter was reset")
			require.Less(t, read, int64(200), "the statement looked up every row it counted or sorted")
		})
	}

	// Past planOffset the plan is compiled for another offset than it runs at.
	deep := db.ListQuery{Rows: core.RowReach{All: true}, Limit: 20, Offset: 5000, Sort: newest, Filters: map[string]any{"state": "live"}}
	items, err := store.ListPage(common, sc.Name, deep)
	require.NoError(t, err)
	require.Len(t, items, 20)
	for i, item := range items {
		require.Equal(t, time.Date(2026, 1, 1, 0, 0, 55000-i, 0, time.UTC), item.CreatedAt.UTC())
	}
}
