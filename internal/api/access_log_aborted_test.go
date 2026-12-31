package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/metrics"
)

// A handler that cuts its response panics with http.ErrAbortHandler and never
// returns. The request still leaves one access line, which says the response
// was cut because its status is a 200, and one count. The panic still reaches
// the server, which is what closes the connection.
func TestAccessLog_AbortedResponseIsLoggedAndCounted(t *testing.T) {
	for _, tc := range []struct {
		name        string
		abort       bool
		wantAborted any
	}{
		{"cut", true, true},
		{"whole", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metrics.ResetForTesting()
			metrics.Init()
			logged := captureAccessLog(t)

			r := chi.NewRouter()
			r.Use(structuredLogger)
			r.Use(middleware.Recoverer)
			r.Get("/export/{id}", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("half"))
				if tc.abort {
					panic(http.ErrAbortHandler)
				}
			})
			serve := func() {
				r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/export/7", nil))
			}
			if tc.abort {
				require.PanicsWithValue(t, http.ErrAbortHandler, serve)
			} else {
				serve()
			}

			lines := logged.requestLines()
			require.Len(t, lines, 1)
			assert.Equal(t, tc.wantAborted, lines[0]["aborted"])
			assert.Equal(t, "/export/{id}", lines[0]["route"])
			assert.EqualValues(t, http.StatusOK, lines[0]["status"])
			assert.EqualValues(t, len("half"), lines[0]["bytes"])

			scrape := httptest.NewRecorder()
			metrics.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			assert.Contains(t, scrape.Body.String(), `lyeve_requests_total{code="2xx",method="GET",plugin="core",tenant="-"} 1`)
			assert.Contains(t, scrape.Body.String(), `lyeve_requests_in_flight{plugin="core",tenant="-"} 0`)
		})
	}
}
