//go:build !mutest

package db_test

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A filter on a text field with options matches the exact value on every
// database, on the listed type and through a relation, and an index on the
// field still finds the rows. Text without options compares by the
// database's collation.
func TestContentStore_OptionFilterMatchesTheExactValue(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := tenant.WithID(context.Background(), "t1")
		reg := newTestRegistry(t, pool)
		options := []string{"open", "Open", "open ", "café", "cafe"}
		require.NoError(t, reg.Upsert(ctx, &domain.Schema{Name: "option_stages",
			Fields: []domain.SchemaField{{Name: "state", FieldType: "text", Options: options}}}))
		require.NoError(t, reg.Upsert(ctx, &domain.Schema{Name: "option_items", Fields: []domain.SchemaField{
			{Name: "name", FieldType: "text"},
			{Name: "note", FieldType: "text"},
			{Name: "state", FieldType: "text", Options: options},
			{Name: "stage", FieldType: "relation", RelationTo: "option_stages", RelationType: core.RelBelongsTo},
		}}))
		store := db.NewContentStore(pool, reg.Source())
		for name, state := range map[string]string{
			"lower": "open", "lower2": "open", "upper": "Open", "upper2": "Open", "padded": "open ",
			"accent": "café", "plain": "cafe", "blank": "",
		} {
			stage, err := store.Insert(ctx, "option_stages", map[string]any{"state": state})
			require.NoError(t, err)
			_, err = store.Insert(ctx, "option_items", map[string]any{"name": name, "note": state, "state": state, "stage": stage.ID})
			require.NoError(t, err)
		}
		_, err := store.Insert(ctx, "option_items", map[string]any{"name": "none"})
		require.NoError(t, err)

		gate := func(context.Context, string) (func(string) bool, bool, core.RowReach, bool, error) {
			return nil, true, allRows, true, nil
		}
		names := func(q db.ListQuery) []string {
			t.Helper()
			q.Rows, q.Limit, q.PathGate = allRows, 50, gate
			items, err := store.ListPage(ctx, "option_items", q)
			require.NoError(t, err)
			counted, err := store.Aggregate(ctx, "option_items", q, "state")
			require.NoError(t, err)
			assert.Equal(t, int64(len(items)), counted.Count, "the count holds the rows of the list")
			out := make([]string, 0, len(items))
			for _, item := range items {
				out = append(out, item.Data["name"].(string))
			}
			slices.Sort(out)
			return out
		}
		for _, tc := range []struct {
			op     string
			values []any
			want   []string
		}{
			{db.OpEqual, []any{"open"}, []string{"lower", "lower2"}},
			{db.OpEqual, []any{"Open"}, []string{"upper", "upper2"}},
			{db.OpEqual, []any{"open "}, []string{"padded"}},
			{db.OpEqual, []any{"cafe"}, []string{"plain"}},
			{db.OpEqual, []any{"OPEN"}, []string{}},
			{db.OpIn, []any{"open", "café"}, []string{"accent", "lower", "lower2"}},
			{db.OpNotEqual, []any{"open"}, []string{"accent", "blank", "none", "padded", "plain", "upper", "upper2"}},
			{db.OpNotIn, []any{"open", "café"}, []string{"blank", "none", "padded", "plain", "upper", "upper2"}},
		} {
			own := db.ListQuery{Conditions: []db.ListCondition{{Column: "state", Op: tc.op, Values: tc.values}}}
			if tc.op == db.OpEqual {
				own = db.ListQuery{Filters: map[string]any{"state": tc.values[0]}}
			}
			assert.Equal(t, tc.want, names(own), "%s %q", tc.op, tc.values)
			assert.Equal(t, tc.want, names(db.ListQuery{Conditions: []db.ListCondition{
				{Column: "stage.state", Op: tc.op, Values: tc.values}}}), "through a relation, %s %q", tc.op, tc.values)
		}

		folded := []string{"lower", "lower2"}
		if pool.Engine() != "postgres" {
			folded = []string{"lower", "lower2", "padded", "upper", "upper2"}
		}
		assert.Equal(t, folded, names(db.ListQuery{Filters: map[string]any{"note": "open"}}), "text without options")
		assert.Equal(t, folded, names(db.ListQuery{Conditions: []db.ListCondition{
			{Column: "note", Op: db.OpIn, Values: []any{"open"}}}}), "text without options, in")
	})
}

// The exact comparison reads a computed value, which no index holds, so the
// filter keeps the plain one beside it for the index.
func TestContentStore_OptionFilterSeeksTheIndex(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := tenant.WithID(context.Background(), "t1")
		reg := newTestRegistry(t, pool)
		require.NoError(t, reg.Upsert(ctx, &domain.Schema{Name: "option_seek", Fields: []domain.SchemaField{
			{Name: "state", FieldType: "text", Indexed: true, Options: []string{"open", "closed", "lost"}}}}))
		table := domain.TableName("option_seek")
		exec := func(stmt string) {
			t.Helper()
			_, err := pool.Exec(ctx, stmt)
			require.NoError(t, err, stmt)
		}
		// The column types and the index an install gives an indexed field.
		switch pool.Engine() {
		case "mysql":
			exec("ALTER TABLE " + table + " MODIFY state VARCHAR(255)")
			exec("CREATE INDEX option_seek_state ON " + table + " (tenant_id, state)")
		case "mssql":
			exec("ALTER TABLE " + table + " ALTER COLUMN tenant_id NVARCHAR(64) NOT NULL")
			exec("ALTER TABLE " + table + " ALTER COLUMN state NVARCHAR(255)")
			exec("CREATE INDEX option_seek_state ON " + table + " (state)")
		default:
			exec("CREATE INDEX option_seek_state ON " + table + " (tenant_id, state)")
		}
		rows := make([]map[string]any, 5000)
		for i := range rows {
			rows[i] = map[string]any{"state": "closed"}
		}
		rows[10]["state"], rows[20]["state"], rows[30]["state"] = "open", "open", "lost"
		rec := &lastQuery{DB: pool}
		store := db.NewContentStore(rec, reg.Source())
		for chunk := range slices.Chunk(rows, 500) {
			_, err := store.BulkInsert(ctx, "option_seek", chunk)
			require.NoError(t, err)
		}
		switch pool.Engine() {
		case "postgres":
			exec("ANALYZE " + table)
		case "mysql":
			exec("ANALYZE TABLE " + table)
		case "mssql":
			exec("UPDATE STATISTICS " + table)
		}

		for name, tc := range map[string]struct {
			q    db.ListQuery
			want int
		}{
			"equality": {db.ListQuery{Filters: map[string]any{"state": "open"}}, 2},
			"in":       {db.ListQuery{Conditions: []db.ListCondition{{Column: "state", Op: db.OpIn, Values: []any{"open", "lost"}}}}, 3},
		} {
			tc.q.Rows, tc.q.Limit = allRows, 20
			items, err := store.ListPage(ctx, "option_seek", tc.q)
			require.NoError(t, err, name)
			assert.Len(t, items, tc.want, name)
			assertSeeksState(t, ctx, pool, name, rec)
		}
	})
}

// assertSeeksState fails unless the list rec saw last reads option_seek_state
// at the values of state it filters on.
func assertSeeksState(t *testing.T, ctx context.Context, pool db.DB, name string, rec *lastQuery) {
	t.Helper()
	switch pool.Engine() {
	case "mssql":
		row, err := pool.QueryRow(ctx, `SELECT TOP 1 CAST(qp.query_plan AS NVARCHAR(MAX))
			FROM sys.dm_exec_query_stats qs
			CROSS APPLY sys.dm_exec_sql_text(qs.sql_handle) st
			CROSS APPLY sys.dm_exec_query_plan(qs.plan_handle) qp
			WHERE CHARINDEX($1, st.text) > 0 ORDER BY qs.last_execution_time DESC`, rec.text[:strings.Index(rec.text, "$")])
		require.NoError(t, err)
		var plan string
		require.NoError(t, row.Scan(&plan))
		seeks := strings.Join(regexp.MustCompile(`(?s)<SeekPredicates>.*?</SeekPredicates>`).FindAllString(plan, -1), "\n")
		assert.Contains(t, seeks, `Column="state"`, "%s does not seek the state", name)
	case "mysql":
		row, err := pool.QueryRow(ctx, "EXPLAIN FORMAT=TREE "+rec.text, rec.args...)
		require.NoError(t, err)
		var plan string
		require.NoError(t, row.Scan(&plan))
		assert.Regexp(t, `(?i)(index lookup|index range scan) on r using option_seek_state .*state ?=`, plan, name)
	default:
		plan := explain(t, pool, rec.text, rec.args)
		assert.Regexp(t, `(?s)option_seek_state.*Index Cond: .*state`, plan, name)
	}
}
