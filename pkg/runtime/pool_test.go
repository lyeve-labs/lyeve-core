package runtime

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// The pool the engine boots with traces its queries and reads QuerierRO from
// the replica the config names. The replica here is a second database that
// never receives the primary's writes, so it stands in for one that lags
// without end, and the reads show what a QuerierRO caller sees under lag.
func TestOpenPool_TracesQueriesAndReadsTheReplica(t *testing.T) {
	for _, tc := range []struct {
		dialect string
		open    func(*testing.T) (db.DB, string)
	}{
		{"postgres", testdb.PostgresWithDSN},
		{"mysql", testdb.MySQLWithDSN},
		{"mssql", testdb.MSSQLWithDSN},
	} {
		t.Run(tc.dialect, func(t *testing.T) {
			if !testdb.ShouldTest(tc.dialect) {
				t.Skip("dialect not enabled")
			}
			ctx := context.Background()
			primary, primaryDSN := tc.open(t)
			replica, replicaDSN := tc.open(t)
			const ddl = `CREATE TABLE replica_probe (name VARCHAR(40))`
			for _, d := range []db.DB{primary, replica} {
				_, err := d.Exec(ctx, ddl)
				require.NoError(t, err)
			}

			spans := tracetest.NewSpanRecorder()
			prev := otel.GetTracerProvider()
			otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)))
			t.Cleanup(func() { otel.SetTracerProvider(prev) })

			cfg := &config.Config{
				DatabaseURL:             primaryDSN,
				DatabaseReplicaURL:      replicaDSN,
				DatabaseReplicaMaxConns: 2,
				OTLPEndpoint:            "http://127.0.0.1:4318",
			}
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			pool, err := openPool(cfg, "lyeve-core", db.ConnectOptions{MaxConns: 4}, logger)
			require.NoError(t, err)
			t.Cleanup(func() { pool.Close() })

			_, err = pool.Exec(ctx, `INSERT INTO replica_probe (name) VALUES ($1)`, "written")
			require.NoError(t, err)
			var traced bool
			for _, s := range spans.Ended() {
				traced = traced || s.Name() == "db.exec"
			}
			require.True(t, traced, "the insert ran with no DB span")

			count := func(ctx context.Context, q interface {
				QueryRow(context.Context, string, ...any) (*sql.Row, error)
			}) int {
				t.Helper()
				row, err := q.QueryRow(ctx, `SELECT COUNT(*) FROM replica_probe`)
				require.NoError(t, err)
				var n int
				require.NoError(t, row.Scan(&n))
				return n
			}
			require.Equal(t, 1, count(ctx, pool), "the primary reads its own write")

			ro, err := pool.QuerierRO(ctx)
			require.NoError(t, err)
			require.Equal(t, 0, count(ctx, ro), "QuerierRO read the primary, not the replica")

			// A request pinned to a tenant connection reads that connection
			// through QuerierRO, so it sees its own write whatever the
			// replica lags.
			const tenant = "acme"
			var tenancy db.Tenancy
			switch tc.dialect {
			case "postgres":
				tenancy = db.NewPostgresSchemaTenancy(core.TenantIDFromCtx)
			case "mysql":
				tenancy = db.NewMySQLDatabaseTenancy(core.TenantIDFromCtx, db.DatabaseNameOf(pool))
			case "mssql":
				tenancy = db.NewMSSQLDatabaseTenancy(core.TenantIDFromCtx, db.DatabaseNameOf(pool))
			}
			lc := db.NewLazyTenantConn(pool.SQLDB(), tenancy)
			t.Cleanup(func() { lc.Release(tenant) })
			pinned := db.WithLazyTenantConn(core.WithTenantID(ctx, tenant), lc)
			ro, err = pool.QuerierRO(pinned)
			require.NoError(t, err)
			require.Equal(t, 1, count(pinned, ro), "a pinned request read the replica")

			// Close shuts the replica pool with the primary's. QuerierRO
			// pings the replica, so it answers until that pool is closed.
			lc.Release(tenant)
			require.NoError(t, pool.Close())
			_, err = pool.QuerierRO(ctx)
			require.Error(t, err, "the replica pool outlived Close")
		})
	}
}
