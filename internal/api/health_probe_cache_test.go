package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// probeFlood is how many requests one test sends to each probe at once.
const probeFlood = 1000

// countingProbes registers a database-like liveness check and a readiness-only
// check that count their calls and take a little time, as a real ping does.
func countingProbes() (reg *ProbeRegistry, live, ready *atomic.Int64) {
	reg = NewProbeRegistry()
	live, ready = new(atomic.Int64), new(atomic.Int64)
	reg.Add(ProbeCheck{Name: "database", Required: true, Liveness: true, Check: func(context.Context) error {
		live.Add(1)
		time.Sleep(5 * time.Millisecond)
		return nil
	}})
	reg.Add(ProbeCheck{Name: "storage", Required: true, Check: func(context.Context) error {
		ready.Add(1)
		time.Sleep(5 * time.Millisecond)
		return nil
	}})
	return reg, live, ready
}

// flood sends n concurrent GETs for path and returns the status of each.
func flood(h http.Handler, path string, n int) map[int]int {
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		statuses = map[int]int{}
	)
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			mu.Lock()
			statuses[rec.Code]++
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	return statuses
}

// The probes are never rate limited, so a flood of them must not turn into a
// flood of database pings and dependency checks: requests inside one window
// share one evaluation.
func TestHealthProbes_AFloodSharesOneEvaluation(t *testing.T) {
	reg, live, ready := countingProbes()
	_, ok := reg.Startup(context.Background())
	require.True(t, ok)
	live.Store(0)
	ready.Store(0)

	cfg := testConfig()
	cfg.RateLimitRPS, cfg.RateLimitBurst = 1, 3
	router, err := NewAPIRouter(&fakeDB{engine: "postgres"}, cfg, nil, WithLifetime(testLifetime(t)), WithHealthProbes(reg))
	require.NoError(t, err)

	began := time.Now()
	readyz := flood(router, "/readyz", probeFlood)
	readinessRuns := ready.Load()
	healthz := flood(router, "/healthz", probeFlood)
	took := time.Since(began)

	t.Logf("%d /readyz ran the readiness checks %d times, then %d /healthz left %d database pings in all, in %s",
		probeFlood, readinessRuns, probeFlood, live.Load(), took)
	assert.Equal(t, map[int]int{http.StatusOK: probeFlood}, readyz, "every /readyz answers")
	assert.Equal(t, map[int]int{http.StatusOK: probeFlood}, healthz, "every /healthz answers")

	// Each check runs at most once per window the floods spanned. A window
	// is a second, so a burst that straddles a boundary may run twice.
	windows := int64(took/probeReportMaxAge) + 2
	assert.LessOrEqual(t, readinessRuns, windows, "%d /readyz ran the readiness checks %d times in %s", probeFlood, readinessRuns, took)
	assert.LessOrEqual(t, ready.Load(), windows, "/healthz runs no readiness check")
	assert.LessOrEqual(t, live.Load(), 2*windows, "%d /readyz and %d /healthz pinged the database %d times in %s", probeFlood, probeFlood, live.Load(), took)
}

// A report is reused only while it is young, so a dependency that recovers
// or fails is seen within the window.
func TestHealthProbes_AReportExpiresAfterItsWindow(t *testing.T) {
	reg, live, ready := countingProbes()

	_, ok := reg.Readiness(context.Background())
	require.True(t, ok)
	_, _ = reg.Liveness(context.Background())
	_, _ = reg.Readiness(context.Background())
	assert.EqualValues(t, 1, ready.Load(), "a second readiness call inside the window reuses the report")
	assert.EqualValues(t, 2, live.Load(), "liveness keeps a report of its own")

	time.Sleep(probeReportMaxAge + 50*time.Millisecond)
	_, _ = reg.Readiness(context.Background())
	assert.EqualValues(t, 2, ready.Load(), "a report older than the window is evaluated again")
}

// A caller that gives up must not leave a failed report for everyone else:
// the shared evaluation runs on past the first caller's cancellation.
func TestHealthProbes_ACanceledCallerDoesNotFailTheSharedReport(t *testing.T) {
	reg := NewProbeRegistry()
	reg.Add(ProbeCheck{Name: "storage", Required: true, Check: func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
			return nil
		}
	}})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, ok := reg.Readiness(ctx)
	assert.True(t, ok, "the canceled caller still gets the evaluation's result")
	_, ok = reg.Readiness(context.Background())
	assert.True(t, ok, "the next caller reads a passing report")
}
