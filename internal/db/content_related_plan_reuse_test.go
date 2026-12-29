//go:build !mutest

package db_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A read of an entry's related entries on SQL Server reads what that entry's
// own links need, whichever entry ran the same statement before it. The kept
// plan of an entry with many links walks the related table newest first until
// the page fills, so an entry with three old links read every row through it.
// The comparison on a write shows that here, and the page takes the same hint.
// The kept plan of an entry with few links looks each of them up by key, so
// one with many links looked up all of them to serve a page.
func TestContentStore_RelatedReadsOnSQLServerKeepNoPlanOfAnotherEntry(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mssql") {
		t.Skip("CI_DIALECT != mssql")
	}
	ctx := tenant.WithID(context.Background(), "acme")
	pool := testdb.MSSQL(t)
	reg := newTestRegistry(t, pool)
	const posts, entries = "related_plan_posts", "related_plan_entries"
	title := domain.SchemaField{Name: "title", FieldType: "text"}
	linked := domain.SchemaField{Name: "linked", FieldType: "relation", RelationType: domain.RelManyToMany, RelationTo: entries}
	for _, sc := range []*domain.Schema{
		{Name: posts, WithCreatedAt: true, WithUpdatedAt: true, Fields: []domain.SchemaField{title}},
		{Name: entries, WithCreatedAt: true, WithUpdatedAt: true, Fields: []domain.SchemaField{title,
			{Name: "author", FieldType: "relation", RelationType: domain.RelBelongsTo, RelationTo: posts}}},
		{Name: posts, WithCreatedAt: true, WithUpdatedAt: true, Fields: []domain.SchemaField{title, linked,
			{Name: "written", FieldType: "relation", RelationType: domain.RelHasMany, RelationTo: entries}}},
	} {
		require.NoError(t, reg.Upsert(ctx, sc), sc.Name)
	}
	t.Cleanup(func() {
		_ = reg.Delete(ctx, entries)
		_ = reg.Delete(ctx, posts)
	})
	postTable, entryTable, pivot := domain.TableName(posts), domain.TableName(entries), domain.PivotTableName(posts, entries)
	postCol, entryCol := posts+"_id", entries+"_id"
	postID := func(n string) string {
		return `CAST(HASHBYTES('MD5', CONCAT('post', ` + n + `)) AS UNIQUEIDENTIFIER)`
	}
	for _, stmt := range []string{
		// The types an install gives the columns, and the indexes it builds.
		`ALTER TABLE ` + entryTable + ` ALTER COLUMN tenant_id NVARCHAR(64) NOT NULL`,
		`CREATE INDEX related_plan_tenant ON ` + entryTable + ` (tenant_id, created_at)`,
		`CREATE INDEX related_plan_author ON ` + entryTable + ` (author_id)`,
		`CREATE INDEX related_plan_entry ON ` + pivot + ` (` + entryCol + `)`,
		`INSERT INTO ` + postTable + ` (id, tenant_id, title)
		 SELECT ` + postID("n") + `, 'acme', 'post'
		 FROM (SELECT TOP 20001 ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) - 1 n FROM sys.all_columns a CROSS JOIN sys.all_columns b) q`,
		// Post 0 has every fifteenth entry, 4,000 in all. Each other post has
		// two or three neighbors, and posts 1 and 2 the six oldest.
		`INSERT INTO ` + entryTable + ` (id, tenant_id, created_at, title, author_id)
		 SELECT NEWID(), 'acme', DATEADD(second, n, '2026-01-01'), 'entry', ` + postID("CASE WHEN n % 15 = 0 THEN 0 ELSE 1 + (n - 1) / 3 END") + `
		 FROM (SELECT TOP 60000 ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) n FROM sys.all_columns a CROSS JOIN sys.all_columns b) q`,
		`INSERT INTO ` + pivot + ` (` + postCol + `, ` + entryCol + `, tenant_id) SELECT author_id, id, tenant_id FROM ` + entryTable,
		`UPDATE STATISTICS ` + entryTable + ` WITH FULLSCAN`,
		`UPDATE STATISTICS ` + pivot + ` WITH FULLSCAN`,
	} {
		_, err := pool.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	post := func(n int) uuid.UUID {
		t.Helper()
		row, err := pool.QueryRow(ctx, `SELECT CAST(`+postID(fmt.Sprint(n))+` AS NVARCHAR(36))`)
		require.NoError(t, err)
		var id string
		require.NoError(t, row.Scan(&id))
		return uuid.MustParse(id)
	}
	many, few := post(0), post(1)
	// The rows the two tables' indexes have fetched by key, over every
	// statement.
	lookups := func() int64 {
		t.Helper()
		row, err := pool.QueryRow(ctx, `SELECT SUM(singleton_lookup_count) FROM sys.dm_db_index_operational_stats(DB_ID(), NULL, NULL, NULL)
			WHERE object_id IN (OBJECT_ID($1), OBJECT_ID($2))`, entryTable, pivot)
		require.NoError(t, err)
		var n int64
		require.NoError(t, row.Scan(&n))
		return n
	}

	store := db.NewContentStore(pool, reg.Source())
	all := core.RowReach{All: true}
	listed := func(t *testing.T, id uuid.UUID) int {
		items, total, err := store.ListRelated(ctx, posts, id, linked, 20, 0, true, all)
		require.NoError(t, err)
		if id == many {
			require.Equal(t, 4000, total)
			return len(items)
		}
		require.Equal(t, len(items), total)
		return total
	}
	populated := func(field string) func(*testing.T, uuid.UUID) int {
		return func(t *testing.T, id uuid.UUID) int {
			item := &domain.Content{ID: id, SchemaName: posts, Data: map[string]any{}}
			require.NoError(t, store.PopulateStrict(ctx, []*domain.Content{item}, domain.PopulateConfig{Paths: []string{field}}, nil, nil))
			related, ok := item.Data[field].([]map[string]any)
			require.True(t, ok, "%T", item.Data[field])
			return len(related)
		}
	}
	// A write that sends back what a read returned is compared with the
	// stored entries, and one that sends anything else is refused.
	var own []any
	rows, err := pool.Query(ctx, `SELECT CAST(id AS NVARCHAR(36)) FROM `+entryTable+` WHERE author_id = $1`, few)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		own = append(own, id)
	}
	require.NoError(t, rows.Err())
	require.Len(t, own, 3)
	written := func(t *testing.T, id uuid.UUID) int {
		current, err := store.GetByID(ctx, posts, id)
		require.NoError(t, err)
		_, err = store.Update(ctx, posts, id, map[string]any{"title": "again", "written": own}, current.UpdatedAt)
		if id == many {
			require.ErrorIs(t, err, domain.ErrValidation)
			return 0
		}
		require.NoError(t, err)
		return len(own)
	}

	for _, tc := range []struct {
		name        string
		read        func(*testing.T, uuid.UUID) int
		first, then uuid.UUID
		want        int
	}{
		{"many links listed after few", listed, few, many, 20},
		{"many entries populated by key after few", populated("written"), few, many, 4000},
		{"many links populated after few", populated("linked"), few, many, 4000},
		{"few entries compared on a write after many", written, many, few, 3},
		{"many entries compared on a write after few", written, few, many, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pool.Exec(ctx, `ALTER DATABASE SCOPED CONFIGURATION CLEAR PROCEDURE_CACHE`)
			require.NoError(t, err)
			tc.read(t, tc.first)
			before := lookups()
			require.Equal(t, tc.want, tc.read(t, tc.then))
			read := lookups() - before
			t.Logf("%d rows", read)
			require.GreaterOrEqual(t, read, int64(0), "the counter was reset")
			require.Less(t, read, int64(1000), "the read looked up every row of the table or every link")
		})
	}
}
