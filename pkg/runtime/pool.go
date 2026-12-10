package runtime

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/tracing"
)

// openPool connects the engine's database pool and wires what the config asks
// of it: an OTel span on every query, the read replica behind QuerierRO, and
// the slow query tracer.
func openPool(cfg *config.Config, serviceName string, poolOpts db.ConnectOptions, logger *slog.Logger) (db.DB, error) {
	pool, err := db.ConnectWithOptions(context.Background(), cfg.DatabaseURL, poolOpts)
	if err != nil {
		logger.Error("failed to connect to database", "err", err)
		return nil, fmt.Errorf("db connect: %w", err)
	}

	// Inject DB tracer so every QueryRow/Query/Exec/Begin gets an OTel span.
	if cfg.OTLPEndpoint != "" {
		if setter, ok := interface{}(pool).(interface{ SetDBTracer(*tracing.DBTracer) }); ok {
			setter.SetDBTracer(tracing.NewDBTracer(serviceName))
			logger.Info("db tracing enabled",
				"service", serviceName,
				"otlp_endpoint", cfg.OTLPEndpoint,
			)
		}
	}

	// Read replica
	// Connect a separate read-only pool when DATABASE_REPLICA_URL is set.
	// QuerierRO delegates reads (schema listings and counts) to this pool,
	// reducing load on the primary. When unset, QuerierRO reads from the
	// primary.
	if cfg.DatabaseReplicaURL != "" {
		if err := db.ConnectReplica(context.Background(), pool, cfg.DatabaseReplicaURL, cfg.DatabaseReplicaMaxConns); err != nil {
			logger.Warn("read replica unavailable - falling back to primary for all reads",
				"err", err,
				"replica_url", db.RedactDSN(cfg.DatabaseReplicaURL),
			)
		} else {
			logger.Info("read replica connected",
				"replica_url", db.RedactDSN(cfg.DatabaseReplicaURL),
				"max_conns", cfg.DatabaseReplicaMaxConns,
			)
		}
	}
	// Slow query tracer, last: the span and the replica above are set on the
	// concrete pool, which the wrapper hides. It keeps a ring buffer of the
	// slowest queries per dialect for the pool health endpoint.
	return db.NewSlowQueryTracer(pool, 50), nil
}
