package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// More requests than the pool holds arrive while the database is stalled.
// The ones holding a connection finish, and every other one answers 503 with
// Retry-After and the busy code within the bound, whether its handler
// reported the failed read through the store helper or wrote a 500 itself.
// Before the bound they all waited for as long as the database stalled.
func TestDatabaseBusy_ExcessRequestsAnswer503WithinTheBound(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	dialects := []struct {
		name  string
		open  func(*testing.T, int) db.DB
		stall string
	}{
		{"postgres", testdb.PostgresWithMaxConns, "SELECT pg_sleep(2)"},
		{"mysql", testdb.MySQLWithMaxConns, "SELECT SLEEP(2)"},
		{"mssql", testdb.MSSQLWithMaxConns, "WAITFOR DELAY '00:00:02'"},
	}
	const (
		poolSize = 2
		callers  = 8
		bound    = 300 * time.Millisecond
	)
	for _, d := range dialects {
		t.Run(d.name, func(t *testing.T) {
			if !testdb.ShouldTest(d.name) {
				t.Skipf("%s not enabled", d.name)
			}
			pool := d.open(t, poolSize)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := pool.Exec(r.Context(), d.stall); err != nil {
					if r.URL.Query().Has("raw") {
						httpx.Error(w, http.StatusInternalServerError, "failed")
						return
					}
					httpx.StoreError(w, r, err, "failed")
					return
				}
				w.WriteHeader(http.StatusOK)
			})
			srv := httptest.NewServer(databaseBusy(bound)(handler))
			t.Cleanup(srv.Close)

			type answer struct {
				status     int
				retryAfter string
				code       string
				took       time.Duration
			}
			answers := make(chan answer, callers)
			var wg sync.WaitGroup
			for i := 0; i < callers; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					url := srv.URL + "/api/v1/content"
					if i%2 == 1 {
						url += "?raw=1"
					}
					start := time.Now()
					resp, err := http.Get(url)
					if !assert.NoError(t, err) {
						return
					}
					defer resp.Body.Close()
					var body struct {
						Code string `json:"code"`
					}
					_ = json.NewDecoder(resp.Body).Decode(&body)
					answers <- answer{resp.StatusCode, resp.Header.Get("Retry-After"), body.Code, time.Since(start)}
				}(i)
			}
			wg.Wait()
			close(answers)

			served, refused := 0, 0
			for a := range answers {
				switch a.status {
				case http.StatusOK:
					served++
				case http.StatusServiceUnavailable:
					refused++
					assert.Equal(t, httpx.DatabaseRetryAfter, a.retryAfter)
					assert.Equal(t, "DATABASE_BUSY", a.code)
					assert.Less(t, a.took, bound+time.Second, "refused within the bound")
				default:
					t.Errorf("unexpected status %d", a.status)
				}
			}
			assert.Equal(t, poolSize, served)
			assert.Equal(t, callers-poolSize, refused)
		})
	}
}

// A request whose acquire nobody refused keeps its handler's answer, a server
// error included.
func TestDatabaseBusy_LeavesOtherAnswersAlone(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		h := DatabaseBusy(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte("own"))
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/content", nil))
		assert.Equal(t, status, rec.Code)
		assert.Equal(t, "own", rec.Body.String())
		assert.Empty(t, rec.Header().Get("Retry-After"))
	}
}

// The bound a request waits under is the engine's limit unless the shedder
// shortened it.
func TestDatabaseBusy_BoundsAtTheLimit(t *testing.T) {
	var got time.Duration
	h := DatabaseBusy(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, scope := engine.WithAcquireScope(r.Context(), 0)
		got = scope.Bound()
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/content", nil))
	require.Equal(t, db.AcquireWaitLimit, got)
}

// A handler that leaves a write running after it answers, on a context it
// derived from the request's with context.WithoutCancel, gets that write
// through even when the pool refused the request. The write waits for a
// connection on its own terms once the handler has returned.
func TestDatabaseBusy_WriteAfterTheHandlerReturnsLands(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	dialects := []struct {
		name string
		open func(*testing.T, int) db.DB
	}{
		{"postgres", testdb.PostgresWithMaxConns},
		{"mysql", testdb.MySQLWithMaxConns},
		{"mssql", testdb.MSSQLWithMaxConns},
	}
	for _, d := range dialects {
		t.Run(d.name, func(t *testing.T) {
			if !testdb.ShouldTest(d.name) {
				t.Skipf("%s not enabled", d.name)
			}
			pool := d.open(t, 1)
			_, err := pool.Exec(context.Background(), "CREATE TABLE late_rows (n INT)")
			require.NoError(t, err)
			held, err := pool.SQLDB().Conn(context.Background())
			require.NoError(t, err)

			var later context.Context
			h := databaseBusy(200 * time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				later = context.WithoutCancel(r.Context())
				_, err := pool.Exec(r.Context(), "SELECT 1")
				httpx.StoreError(w, r, err, "failed")
			}))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/content", nil))
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)

			time.AfterFunc(300*time.Millisecond, func() { _ = held.Close() })
			_, err = pool.Exec(later, "INSERT INTO late_rows (n) VALUES ($1)", 1)
			require.NoError(t, err)
			var n int
			row, err := pool.QueryRow(context.Background(), "SELECT COUNT(*) FROM late_rows")
			require.NoError(t, err)
			require.NoError(t, row.Scan(&n))
			assert.Equal(t, 1, n)
		})
	}
}
