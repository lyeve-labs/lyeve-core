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

// An organization's rows join the ones the person owns and the ones their
// parents open, and a row reached several ways is listed once.
func TestContentStore_ListServesTheOrganizationsRows(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := tenant.WithID(context.Background(), "t1")
		schemas := newTestRegistry(t, pool)
		require.NoError(t, schemas.Upsert(ctx, &domain.Schema{Name: "shared_tickets", WithOwner: true, WithOrganization: true, WithSoftDelete: true,
			Fields: []domain.SchemaField{{Name: "title", FieldType: "text"}}}))
		require.NoError(t, schemas.Upsert(ctx, &domain.Schema{Name: "shared_messages", WithOwner: true, WithOrganization: true, Fields: []domain.SchemaField{
			{Name: "body", FieldType: "text"},
			{Name: "ticket", FieldType: "relation", RelationTo: "shared_tickets", RelationType: core.RelBelongsTo}}}))
		store := db.NewContentStore(pool, schemas.Source())

		person, org := uuid.New(), uuid.New()
		me, colleague := db.Writer{Owner: person, Org: org}, db.Writer{Owner: uuid.New(), Org: org}
		before, stranger := db.Writer{Owner: person}, db.Writer{Owner: uuid.New(), Org: uuid.New()}
		add := func(ctx context.Context, by db.Writer, schema string, data map[string]any) uuid.UUID {
			t.Helper()
			c, err := store.Insert(db.WithWriter(ctx, by), schema, data)
			require.NoError(t, err)
			return c.ID
		}
		ticket := func(by db.Writer) uuid.UUID { return add(ctx, by, "shared_tickets", map[string]any{"title": "t"}) }
		message := func(by db.Writer, on uuid.UUID) uuid.UUID {
			return add(ctx, by, "shared_messages", map[string]any{"body": "m", "ticket": on})
		}
		ours, mine, theirs, gone := ticket(colleague), ticket(before), ticket(stranger), ticket(colleague)
		both, colleagues, old := message(me, theirs), message(colleague, theirs), message(before, theirs)
		onOurs, onMine := message(stranger, ours), message(stranger, mine)
		message(stranger, theirs)
		message(stranger, gone)
		message(db.Writer{}, theirs)
		require.NoError(t, store.Delete(ctx, "shared_tickets", gone))
		add(tenant.WithID(ctx, "t2"), me, "shared_messages", map[string]any{"body": "in another tenant"})

		through := func(owner, org uuid.UUID) *core.ParentReach {
			return &core.ParentReach{Schema: "shared_tickets", Column: "ticket_id", SoftDelete: true, Owner: owner, Org: org}
		}
		for name, tc := range map[string]struct {
			reach core.RowReach
			want  []uuid.UUID
		}{
			"organization":             {core.RowReach{Org: org}, []uuid.UUID{both, colleagues}},
			"owner and organization":   {core.RowReach{Owner: person, Org: org}, []uuid.UUID{both, colleagues, old}},
			"through its parent":       {core.RowReach{Parent: through(uuid.Nil, org)}, []uuid.UUID{onOurs}},
			"through either parent":    {core.RowReach{Parent: through(person, org)}, []uuid.UUID{onOurs, onMine}},
			"every way":                {core.RowReach{Owner: person, Org: org, Parent: through(person, org)}, []uuid.UUID{both, colleagues, old, onOurs, onMine}},
			"a parent reached by none": {core.RowReach{Parent: through(uuid.Nil, uuid.Nil)}, nil},
		} {
			for _, sort := range []db.ListSort{{}, {Column: "created_at"}, {Column: "created_at", Desc: true}} {
				page, err := store.ListPage(ctx, "shared_messages", db.ListQuery{Rows: tc.reach, Limit: 20, Sort: sort})
				require.NoError(t, err, name)
				var listed, walked []uuid.UUID
				for _, item := range page {
					listed = append(listed, item.ID)
				}
				assert.ElementsMatch(t, tc.want, listed, "%s, page sorted by %+v", name, sort)
				for cursor := ""; len(walked) < 10; {
					next, err := store.ListCursorSorted(ctx, "shared_messages", cursor, 1, true, sort, tc.reach)
					require.NoError(t, err, name)
					if len(next) == 0 {
						break
					}
					walked, cursor = append(walked, next[0].ID), next[0].ID.String()
				}
				assert.ElementsMatch(t, tc.want, walked, "%s, cursor sorted by %+v", name, sort)
			}
			counted, err := store.Aggregate(ctx, "shared_messages", db.ListQuery{Rows: tc.reach}, "")
			require.NoError(t, err, name)
			assert.Equal(t, int64(len(tc.want)), counted.Count, name)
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
		person, org := threadID("person", 7), threadID("organization", 7)
		through := func(owner, org uuid.UUID) *core.ParentReach {
			return &core.ParentReach{Schema: "plan_tickets", Column: "ticket_id", Owner: owner, Org: org}
		}
		for reached, reach := range map[string]core.RowReach{
			"owner and parent":        {Owner: person, Parent: through(person, uuid.Nil)},
			"owner and organization":  {Owner: person, Org: org},
			"every way at once":       {Owner: person, Org: org, Parent: through(person, org)},
			"organization and parent": {Org: org, Parent: through(uuid.Nil, org)},
			"organization alone":      {Org: org},
		} {
			for name, list := range map[string]func() ([]*domain.Content, error){
				"page": func() ([]*domain.Content, error) {
					return store.ListPage(ctx, "plan_messages", db.ListQuery{Rows: reach, Limit: 20})
				},
				"cursor": func() ([]*domain.Content, error) {
					return store.ListCursorSorted(ctx, "plan_messages", "", 20, true, db.ListSort{}, reach)
				},
			} {
				name = reached + ", " + name
				items, err := list()
				require.NoError(t, err, name)
				require.Len(t, items, 20, name)
				assertSeeksReach(t, ctx, pool, name, rec, reach)
			}
		}
	})
}

// assertSeeksReach fails when the list rec saw last tests its reach against
// each row of the type.
func assertSeeksReach(t *testing.T, ctx context.Context, pool db.DB, name string, rec *lastQuery, reach core.RowReach) {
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
	var plan strings.Builder
	for rows.Next() {
		var text string
		require.NoError(t, rows.Scan(&text))
		for line := range strings.Lines(text) {
			assert.False(t, strings.Contains(line, "Filter:") && strings.Contains(line, perRow), "%s reads every row of the type: %s", name, line)
		}
		plan.WriteString(text)
	}
	require.NoError(t, rows.Err())
	if reach.Owner == uuid.Nil && reach.Parent == nil {
		// One way in is the list's own predicate, which an index answers or
		// the page's order does.
		return
	}
	if reach.Owner != uuid.Nil {
		assert.Contains(t, plan.String(), "own_r", "%s has no seek for the rows a caller owns", name)
	}
	if reach.Org != uuid.Nil {
		assert.Contains(t, plan.String(), "org_r", "%s has no seek for the rows of the caller's organization", name)
	}
}

// threadID is the n-th id of a kind, the same on every run.
func threadID(kind string, n int) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, fmt.Appendf(nil, "%s %d", kind, n))
}

// fillThreads creates plan_tickets and its child plan_messages for tenant t1.
// Each of 200 people owns ten tickets of ten messages, and wrote 50 of the
// 20,000 messages. Four people are in each of 50 organizations, and a row is
// in its owner's. At a few rows a database reads the whole table whichever
// way it is asked.
func fillThreads(t *testing.T, ctx context.Context, pool db.DB, schemas *testRegistry) {
	t.Helper()
	require.NoError(t, schemas.Upsert(ctx, &domain.Schema{Name: "plan_tickets", WithOwner: true, WithOrganization: true,
		Fields: []domain.SchemaField{{Name: "title", FieldType: "text"}}}))
	require.NoError(t, schemas.Upsert(ctx, &domain.Schema{Name: "plan_messages", WithOwner: true, WithOrganization: true, Fields: []domain.SchemaField{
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
			exec("DROP INDEX ix_" + table + "_org ON " + table)
			exec("ALTER TABLE " + table + " ALTER COLUMN tenant_id NVARCHAR(64) NOT NULL")
			exec("CREATE INDEX ix_" + table + "_owner ON " + table + " (tenant_id, _owner)")
			exec("CREATE INDEX ix_" + table + "_org ON " + table + " (tenant_id, _org)")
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
	fill(tickets+" (id, tenant_id, created_at, _owner, _org)", 2000, func(i int) string {
		return fmt.Sprintf("('%s','t1','%s','%s','%s')", threadID("ticket", i), created(i), threadID("person", i%200), threadID("organization", i%50))
	})
	fill(messages+" (id, tenant_id, created_at, _owner, _org, ticket_id)", 20000, func(i int) string {
		owner, org := threadID("person", i%200), "'"+threadID("organization", i%50).String()+"'"
		if i/200%2 == 1 {
			owner, org = threadID("agent", 1), "NULL"
		}
		return fmt.Sprintf("('%s','t1','%s','%s',%s,'%s')", threadID("message", i), created(i), owner, org, threadID("ticket", i%2000))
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
