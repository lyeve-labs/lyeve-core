package db_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
)

// keepPlans makes SQL Server record every statement the test's own database
// compiles from here on, with its plan and what running it cost. The plan cache
// is no place to read them, because it belongs to the whole server, and one
// short of memory empties it within seconds.
func keepPlans(t *testing.T, pool db.DB) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		"ALTER DATABASE CURRENT SET QUERY_STORE = ON (OPERATION_MODE = READ_WRITE, QUERY_CAPTURE_MODE = ALL)")
	require.NoError(t, err)
}

// keptPlan is the plan of the statement like pattern that ran last since
// keepPlans, with the logical reads one run of it takes. The query store shows a
// statement some milliseconds after it ran, so this waits for it.
func keptPlan(t *testing.T, pool db.DB, pattern string) (string, float64) {
	t.Helper()
	var (
		plan  string
		reads float64
	)
	require.Eventually(t, func() bool {
		row, err := pool.QueryRow(context.Background(), `SELECT TOP 1 p.query_plan, s.avg_logical_io_reads
		FROM sys.query_store_plan p
		JOIN sys.query_store_query q ON q.query_id = p.query_id
		JOIN sys.query_store_query_text t ON t.query_text_id = q.query_text_id
		JOIN sys.query_store_runtime_stats s ON s.plan_id = p.plan_id
		WHERE t.query_sql_text LIKE $1
		ORDER BY s.last_execution_time DESC`, pattern)
		return err == nil && row.Scan(&plan, &reads) == nil
	}, 30*time.Second, 20*time.Millisecond, "the query store holds no plan like %s", pattern)
	return plan, reads
}
