package db_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// A pool with no tracer runs its queries inside the request's span. It once
// handed that span to each query, whose deferred End closed it before the
// request had set its route and status.
func TestQuery_UntracedPoolLeavesTheCallersSpanOpen(t *testing.T) {
	bg := context.Background()
	pool := testdb.Postgres(t)
	replicated, dsn := testdb.PostgresWithDSN(t)
	require.NoError(t, db.ConnectReplica(bg, replicated, dsn, 2))

	for _, tc := range []struct {
		name string
		run  func(ctx context.Context) error
	}{
		{"query row", func(ctx context.Context) error {
			_, err := pool.QueryRow(ctx, "SELECT 1")
			return err
		}},
		{"query", func(ctx context.Context) error {
			rows, err := pool.Query(ctx, "SELECT 1")
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			return rows.Err()
		}},
		{"exec", func(ctx context.Context) error {
			_, err := pool.Exec(ctx, "SELECT 1")
			return err
		}},
		{"query row on the replica", func(ctx context.Context) error {
			ro, err := replicated.QuerierRO(ctx)
			if err != nil {
				return err
			}
			_, err = ro.QueryRow(ctx, "SELECT 1")
			return err
		}},
		{"query on the replica", func(ctx context.Context) error {
			ro, err := replicated.QuerierRO(ctx)
			if err != nil {
				return err
			}
			rows, err := ro.Query(ctx, "SELECT 1")
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			return rows.Err()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(tracetest.NewSpanRecorder()))
			ctx, span := tp.Tracer("request").Start(bg, "GET /items/{id}")
			require.NoError(t, tc.run(ctx))
			require.True(t, span.IsRecording(), "the query ended the span of the request it ran in")
		})
	}
}
