//go:build !mutest

package db_test

import (
	"context"
	"fmt"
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
		store := db.NewContentStore(pool, schemas.Source())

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
	})
}

// Each way a caller reaches a row is a seek of its own. Tested by OR against
// each row, the two leave the database no index to start from, so a page read
// every row of the type.
func TestContentStore_ListSeeksEachWayARowIsReached(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := tenant.WithID(context.Background(), "t1")
		schemas := newTestRegistry(t, pool)
		fillThreads(t, ctx, pool, schemas)
		rec := &lastQuery{DB: pool}
		store := db.NewContentStore(rec, schemas.Source())
		person := threadID("person", 7)
		reach := core.RowReach{Owner: person, Parent: &core.ParentReach{Schema: "plan_tickets", Column: "ticket_id", Owner: person}}

		for name, list := range map[string]func() ([]*domain.Content, error){
			"page": func() ([]*domain.Content, error) {
				return store.ListPage(ctx, "plan_messages", db.ListQuery{Rows: reach, Limit: 20})
			},
			"cursor": func() ([]*domain.Content, error) {
				return store.ListCursorSorted(ctx, "plan_messages", "", 20, true, db.ListSort{}, reach)
			},
		} {
			items, err := list()
			require.NoError(t, err, name)
			require.Len(t, items, 20, name)
			assertSeeksReach(t, ctx, pool, name, rec)
		}
	})
}

// assertSeeksReach fails when the list rec saw last tests its reach against
// each row of the type.
func assertSeeksReach(t *testing.T, ctx context.Context, pool db.DB, name string, rec *lastQuery) {
	t.Helper()
	if pool.Engine() == "mssql" {
		// No one operator tells the two plans apart, so this reads the pages
		// the list touched: under 500 by index, and over 8,000 row by row.
		row, err := pool.QueryRow(ctx, `SELECT TOP 1 qs.last_logical_reads
			FROM sys.dm_exec_query_stats qs CROSS APPLY sys.dm_exec_sql_text(qs.sql_handle) st
			WHERE CHARINDEX($1, st.text) > 0 ORDER BY qs.last_execution_time DESC`, rec.text[:strings.Index(rec.text, "$")])
		require.NoError(t, err)
		var pages int64
		require.NoError(t, row.Scan(&pages))
		assert.Less(t, pages, int64(2000), "%s reads every row of the type", name)
		return
	}
	explain, perRow := "EXPLAIN ", "SubPlan"
	if pool.Engine() == "mysql" {
		explain, perRow = "EXPLAIN FORMAT=TREE ", "exists("
	}
	rows, err := pool.Query(ctx, explain+rec.text, rec.args...)
	require.NoError(t, err)
	defer rows.Close()
	seeks := false
	for rows.Next() {
		var text string
		require.NoError(t, rows.Scan(&text))
		for line := range strings.Lines(text) {
			assert.False(t, strings.Contains(line, "Filter:") && strings.Contains(line, perRow), "%s reads every row of the type: %s", name, line)
			seeks = seeks || strings.Contains(line, "own_r")
		}
	}
	require.NoError(t, rows.Err())
	assert.True(t, seeks, "%s has no seek for the rows a caller owns", name)
}

// threadID is the n-th id of a kind, the same on every run.
func threadID(kind string, n int) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, fmt.Appendf(nil, "%s %d", kind, n))
}

// fillThreads creates plan_tickets and its child plan_messages for tenant t1.
// Each of 200 people owns ten tickets of ten messages, and wrote 50 of the
// 20,000 messages. At a few rows a database reads the whole table whichever
// way it is asked.
func fillThreads(t *testing.T, ctx context.Context, pool db.DB, schemas *testRegistry) {
	t.Helper()
	require.NoError(t, schemas.Upsert(ctx, &domain.Schema{Name: "plan_tickets", WithOwner: true,
		Fields: []domain.SchemaField{{Name: "title", FieldType: "text"}}}))
	require.NoError(t, schemas.Upsert(ctx, &domain.Schema{Name: "plan_messages", WithOwner: true, Fields: []domain.SchemaField{
		{Name: "body", FieldType: "text"},
		{Name: "ticket", FieldType: "relation", RelationTo: "plan_tickets", RelationType: core.RelBelongsTo}}}))
	tickets, messages := domain.TableName("plan_tickets"), domain.TableName("plan_messages")
	exec := func(stmt string) {
		t.Helper()
		_, err := pool.Exec(ctx, stmt)
		require.NoError(t, err)
	}
	if pool.Engine() == "mssql" {
		// The type an install gives the column. A parameter is NVARCHAR, so
		// against the VARCHAR of a test table no tenant is a plain seek.
		for _, table := range []string{tickets, messages} {
			exec("DROP INDEX ix_" + table + "_owner ON " + table)
			exec("ALTER TABLE " + table + " ALTER COLUMN tenant_id NVARCHAR(64) NOT NULL")
			exec("CREATE INDEX ix_" + table + "_owner ON " + table + " (tenant_id, _owner)")
		}
	}
	fill := func(into string, n int, row func(i int) string) {
		for start := 0; start < n; start += 1000 {
			var values []string
			for i := start; i < start+1000; i++ {
				values = append(values, row(i))
			}
			exec("INSERT INTO " + into + " VALUES " + strings.Join(values, ","))
		}
	}
	created := func(i int) string { return fmt.Sprintf("2026-01-01 %02d:%02d:%02d", i/3600, i/60%60, i%60) }
	fill(tickets+" (id, tenant_id, created_at, _owner)", 2000, func(i int) string {
		return fmt.Sprintf("('%s','t1','%s','%s')", threadID("ticket", i), created(i), threadID("person", i%200))
	})
	fill(messages+" (id, tenant_id, created_at, _owner, ticket_id)", 20000, func(i int) string {
		owner := threadID("person", i%200)
		if i/200%2 == 1 {
			owner = threadID("agent", 1)
		}
		return fmt.Sprintf("('%s','t1','%s','%s','%s')", threadID("message", i), created(i), owner, threadID("ticket", i%2000))
	})
	// The indexes an install has beside the owner's.
	exec("CREATE INDEX plan_messages_created ON " + messages + " (tenant_id, created_at)")
	exec("CREATE INDEX plan_messages_ticket ON " + messages + " (ticket_id)")
	analyze := map[string]string{"postgres": "ANALYZE ", "mysql": "ANALYZE TABLE ", "mssql": "UPDATE STATISTICS "}[pool.Engine()]
	for _, table := range []string{tickets, messages} {
		// MySQL answers rows, so this is a query on every dialect.
		rows, err := pool.Query(ctx, analyze+table)
		require.NoError(t, err)
		require.NoError(t, rows.Close())
	}
}
