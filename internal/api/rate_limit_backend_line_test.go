package api

import (
	"bytes"
	"log"
	"log/slog"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/config"
)

// RATE_LIMIT_BACKEND=redis takes effect only through a plugin, and nothing
// tells the engine whether one runs a shared limiter. The engine's own limiter
// runs either way, so the line it logs has to hold in both cases. It may not
// tell an operator the setting did nothing while a plugin shares the limit
// across replicas, and it may not warn on an install configured correctly.
// Not parallel-safe: slog.SetDefault is process-wide.
func TestBuiltinMiddleware_RedisBackendLineHoldsWithOrWithoutAPlugin(t *testing.T) {
	var buf bytes.Buffer
	prev, out, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
	})

	applyBuiltinMiddleware(chi.NewRouter(), &config.Config{MaxBodyBytes: 1 << 20, RateLimitRPS: 10, RateLimitBackend: "redis"}, nil)

	line := buf.String()
	require.Contains(t, line, "RATE_LIMIT_BACKEND=redis")
	assert.NotContains(t, line, "needs a plugin", "the line says the setting did nothing")
	assert.Contains(t, line, "beside", "the line does not say the engine's limiter runs beside a plugin's shared one")
	assert.Contains(t, line, "level=INFO", "the line warns on an install configured correctly")
	assert.NotContains(t, line, "not the engine", "the line says the engine never reads the setting")
}
