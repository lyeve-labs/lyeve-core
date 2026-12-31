package middleware_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/middleware"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A handler cuts its response with panic(http.ErrAbortHandler) and never
// returns to the middlewares around it. The request still leaves one row in
// the key's log, one latency sample and one capture, and the panic still
// reaches the server, which is what closes the connection.
func TestCutResponse_IsRecordedOnceByEachMiddleware(t *testing.T) {
	half := func(w http.ResponseWriter) { _, _ = w.Write([]byte("half")) }
	for name, tc := range map[string]struct {
		serve      http.HandlerFunc
		panics     any
		wantStatus int
		wantBody   string
		wantCut    bool
	}{
		"cut after it started": {
			serve:  func(w http.ResponseWriter, _ *http.Request) { half(w); panic(http.ErrAbortHandler) },
			panics: http.ErrAbortHandler, wantStatus: http.StatusOK, wantBody: "half", wantCut: true,
		},
		"cut after a status of its own": {
			serve: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusAccepted)
				panic(http.ErrAbortHandler)
			},
			panics: http.ErrAbortHandler, wantStatus: http.StatusAccepted, wantCut: true,
		},
		"cut after a flush alone": {
			serve: func(w http.ResponseWriter, _ *http.Request) {
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			},
			panics: http.ErrAbortHandler, wantStatus: http.StatusOK, wantCut: true,
		},
		"a second status after the first was sent": {
			serve:      func(w http.ResponseWriter, _ *http.Request) { half(w); w.WriteHeader(http.StatusInternalServerError) },
			wantStatus: http.StatusOK, wantBody: "half",
		},
		"a fault before anything was sent": {
			serve:  func(http.ResponseWriter, *http.Request) { panic("boom") },
			panics: "boom", wantStatus: http.StatusInternalServerError, wantCut: true,
		},
		"whole": {
			serve:      func(w http.ResponseWriter, _ *http.Request) { half(w) },
			wantStatus: http.StatusOK, wantBody: "half",
		},
	} {
		t.Run(name, func(t *testing.T) {
			keyLog, sink, tracker := &auditCapture{}, &testSink{}, middleware.NewLatencyTracker(10, 10)
			r := chi.NewRouter()
			r.Use(tracker.Middleware(), middleware.RequestCapture(sink), middleware.APIKeyAudit(keyLog.logFn(), nil))
			r.Get("/export/{id}", tc.serve)
			serve := func() {
				r.ServeHTTP(httptest.NewRecorder(), withAPIKeyClaims(httptest.NewRequest(http.MethodGet, "/export/7", nil), "key-1"))
			}
			if tc.panics != nil {
				require.PanicsWithValue(t, tc.panics, serve)
			} else {
				serve()
			}

			rows := keyLog.records()
			require.Len(t, rows, 1, "the key's log")
			assert.Equal(t, "/export/7", rows[0].path)
			assert.Equal(t, tc.wantStatus, rows[0].status)

			samples := tracker.All()
			require.Len(t, samples, 1, "the latency samples")
			assert.Equal(t, "/export/{id}", samples[0].Path)
			assert.EqualValues(t, 1, samples[0].Count)

			require.Equal(t, 1, sink.Count(), "the captures")
			entry := sink.Last()
			assert.Equal(t, tc.wantStatus, entry.StatusCode)
			assert.Equal(t, tc.wantBody, string(entry.ResponseBody))
			assert.Equal(t, tc.wantCut, entry.Truncated, "a cut body reads as a prefix")
		})
	}
}

// A handler that took the connection over has answered with its upgrade, also
// when it ends the request with a panic.
func TestTakenOverConnection_IsRecordedAsAnUpgrade(t *testing.T) {
	keyLog, sink, ended := &auditCapture{}, &testSink{}, make(chan any, 1)
	h := middleware.RequestCapture(sink)(middleware.APIKeyAudit(keyLog.logFn(), nil)(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			panic(http.ErrAbortHandler)
		})))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { ended <- recover() }()
		h.ServeHTTP(w, withAPIKeyClaims(r, "key-1"))
	}))
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
	}
	assert.Error(t, err, "the handler closed the connection")
	assert.Equal(t, http.ErrAbortHandler, <-ended)
	require.Len(t, keyLog.records(), 1)
	assert.Equal(t, http.StatusSwitchingProtocols, keyLog.records()[0].status)
	require.Equal(t, 1, sink.Count())
	assert.Equal(t, http.StatusSwitchingProtocols, sink.Last().StatusCode)
}

// The policy, the tenant and the withheld bodies hold for a cut response as
// they do for a whole one.
func TestCutResponse_KeepsTheCaptureRules(t *testing.T) {
	serve := func(policy core.CapturePolicy) *testSink {
		sink := &testSink{}
		h := middleware.RequestCaptureWithPolicy(sink, func(*http.Request) bool { return true }, policy,
			func(_ *http.Request, tenant string) bool { return tenant == "acme" })(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				core.TenantSlotFrom(r.Context()).Set("acme")
				_, _ = w.Write([]byte("secret"))
				panic(http.ErrAbortHandler)
			}))
		req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader("password"))
		ctx, _ := core.WithTenantSlot(req.Context())
		require.PanicsWithValue(t, http.ErrAbortHandler, func() { h.ServeHTTP(httptest.NewRecorder(), req.WithContext(ctx)) })
		return sink
	}

	assert.Zero(t, serve(keepNone{}).Count(), "a request the policy declines")

	sink := serve(keepAll{})
	require.Equal(t, 1, sink.Count())
	entry := sink.Last()
	assert.True(t, entry.BodiesWithheld)
	assert.Empty(t, entry.RequestBody)
	assert.Empty(t, entry.ResponseBody)
	assert.Empty(t, entry.TenantID, "a request about another tenant is filed under none")
	assert.Equal(t, "acme", entry.RequestTenantID)
}

type keepNone struct{}

func (keepNone) CaptureFor(string, string, string) (time.Duration, bool) { return 0, false }
