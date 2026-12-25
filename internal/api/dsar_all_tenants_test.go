package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func exportReq(t *testing.T, body map[string]any) *http.Request {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodPost, "/api/admin/gdpr/export", bytes.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	return r
}

// An install with no tenancy wiring must refuse a cross-tenant request rather
// than answer it from one tenant. Answering narrowly is the defect: the caller
// asked for every tenant, got one, and had no way to tell.
func TestDSARExport_RefusesACrossTenantRequestItCannotAnswer(t *testing.T) {
	h := NewDSARHandler(nil, nil, nil, nil)

	rec := httptest.NewRecorder()
	h.Export(rec, exportReq(t, map[string]any{
		"identifier":  "sam@example.com",
		"all_tenants": true,
	}))

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "cross-tenant export is not available on this engine")
	assert.NotContains(t, rec.Body.String(), "plugins",
		"a refusal must not also return a partial bundle")
}

// The same install answers an ordinary single-tenant export normally, so the
// refusal above is scoped to the sweep rather than breaking the endpoint.
func TestDSARExport_StillAnswersASingleTenantRequestWithNoTenancyWiring(t *testing.T) {
	h := NewDSARHandler(nil, nil, nil, nil)

	rec := httptest.NewRecorder()
	h.Export(rec, exportReq(t, map[string]any{"identifier": "sam@example.com"}))

	assert.Equal(t, http.StatusOK, rec.Code)
	var got compliance.SubjectExportResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "tenant", got.Scope.Mode)
}

func TestDSARExport_SweepsEveryTenantWhenAsked(t *testing.T) {
	lister := func(ctx context.Context) ([]string, error) {
		return []string{"acme", "globex"}, nil
	}
	scope := func(ctx context.Context, tenant string) (context.Context, func(), error) {
		return ctx, func() {}, nil
	}
	h := NewDSARHandler(nil, lister, scope, nil)

	rec := httptest.NewRecorder()
	h.Export(rec, exportReq(t, map[string]any{
		"identifier":  "sam@example.com",
		"all_tenants": true,
	}))

	assert.Equal(t, http.StatusOK, rec.Code)
	var got compliance.SubjectExportResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "all_tenants", got.Scope.Mode)
	assert.Equal(t, 2, got.Scope.Requested)
	assert.Equal(t, 2, got.Scope.Covered)
	assert.ElementsMatch(t, []string{"acme", "globex"}, got.Scope.Tenants)
}

// A client that leaves mid-sweep gets no 200 over the tenants reached before
// it left, which would read as the whole bundle.
func TestDSARExport_AnswersNoBundleWhenTheRequestEndsMidSweep(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lister := func(ctx context.Context) ([]string, error) {
		return []string{"acme", "globex", "initech"}, nil
	}
	scope := func(ctx context.Context, tenant string) (context.Context, func(), error) {
		if tenant == "globex" {
			cancel()
		}
		return ctx, func() {}, nil
	}
	h := NewDSARHandler(nil, lister, scope, nil)

	rec := httptest.NewRecorder()
	h.Export(rec, exportReq(t, map[string]any{
		"identifier":  "sam@example.com",
		"all_tenants": true,
	}).WithContext(ctx))

	assert.NotEqual(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "acme")
}

// The flag has to be asked for. A super_admin carries no tenant claim, so if
// an unscoped request swept by default a forgotten header would read as a
// request for every tenant's data.
func TestDSARExport_DoesNotSweepUnlessAsked(t *testing.T) {
	swept := false
	lister := func(ctx context.Context) ([]string, error) {
		swept = true
		return []string{"acme", "globex"}, nil
	}
	scope := func(ctx context.Context, tenant string) (context.Context, func(), error) {
		return ctx, func() {}, nil
	}
	h := NewDSARHandler(nil, lister, scope, nil)

	rec := httptest.NewRecorder()
	h.Export(rec, exportReq(t, map[string]any{"identifier": "sam@example.com"}))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.False(t, swept, "an export that did not ask for every tenant must not enumerate them")
}

// sweepExporter answers for every tenant, with blob in its rows when set. It
// waits for its context to end when block is set, sleeps for hold, and counts
// how many tenants run at once. With a barrier set, each call waits until that many run together or
// the barrier's timeout passes.
type sweepExporter struct {
	block bool
	hold  time.Duration
	blob  string

	barrier int
	timeout time.Duration

	mu      sync.Mutex
	running int
	peak    int
	arrived int
	release chan struct{}
}

func (e *sweepExporter) ExportSubject(ctx context.Context, _ string) (map[string]any, error) {
	e.mu.Lock()
	e.running++
	e.peak = max(e.peak, e.running)
	if e.release == nil {
		e.release = make(chan struct{})
	}
	e.arrived++
	if e.arrived == e.barrier {
		close(e.release)
	}
	release := e.release
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.running--
		e.mu.Unlock()
	}()
	if e.barrier > 0 {
		select {
		case <-release:
		case <-time.After(e.timeout):
		}
	}
	if e.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	time.Sleep(e.hold)
	return map[string]any{"rows": []map[string]any{{"tenant": core.TenantIDFromCtx(ctx), "blob": e.blob}}}, nil
}

func sweepHandler(t *testing.T, e *sweepExporter, slots *compliance.TenantSlots) *DSARHandler {
	t.Helper()
	compliance.ResetSubjectExporters()
	t.Cleanup(compliance.ResetSubjectExporters)
	compliance.RegisterSubjectExporter(e)
	lister := func(context.Context) ([]string, error) { return []string{"acme", "globex", "initech"}, nil }
	scope := func(ctx context.Context, tenant string) (context.Context, func(), error) {
		return ctx, func() {}, nil
	}
	return NewDSARHandler(nil, lister, scope, slots)
}

// A sweep stuck past its run limit ends there, and the handler answers with
// an error rather than a bundle. The listener's write timeout does not cancel
// the request, so without the limit nothing would end the sweep.
func TestDSARExport_AllTenantsSweepEndsAtItsRunLimit(t *testing.T) {
	h := sweepHandler(t, &sweepExporter{block: true}, compliance.NewTenantSlots(2))
	h.exportRunLimit = 50 * time.Millisecond

	// The request's own context never ends during the test, as a request
	// past the write timeout does not, and is ended at cleanup so a handler
	// that ignores the limit does not hold its goroutine.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Export(rec, exportReq(t, map[string]any{
			"identifier":  "sam@example.com",
			"all_tenants": true,
		}).WithContext(ctx))
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the export did not answer within 5 s of its 50 ms run limit")
	}
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	for _, tenant := range []string{"acme", "globex", "initech"} {
		assert.NotContains(t, rec.Body.String(), tenant)
	}
}

// A sweep that outlasts the listener's write timeout still delivers its
// bundle, because this response alone has no write deadline.
func TestDSARExport_AllTenantsSweepOutlastsTheWriteTimeout(t *testing.T) {
	h := sweepHandler(t, &sweepExporter{hold: 150 * time.Millisecond}, nil)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(h.Export))
	srv.Config.WriteTimeout = 100 * time.Millisecond
	srv.Start()
	defer srv.Close()

	res, err := srv.Client().Post(srv.URL, "application/json",
		strings.NewReader(`{"identifier": "sam@example.com", "all_tenants": true}`))
	require.NoError(t, err, "the export answered nothing")
	defer res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
	var got compliance.SubjectExportResult
	require.NoError(t, json.NewDecoder(res.Body).Decode(&got), "the answer has no readable body")
	assert.Equal(t, 3, got.Scope.Covered)
}

// A client that keeps the connection open and stops reading cannot hold the
// connection, the handler and the bundle past the run limit plus the
// listener's write timeout. The bundle is far larger than the socket buffers,
// so the write blocks until its deadline.
func TestDSARExport_AllTenantsAnswerEndsWhenTheClientStopsReading(t *testing.T) {
	h := sweepHandler(t, &sweepExporter{blob: strings.Repeat("x", 16<<20)}, nil)
	h.exportRunLimit = 100 * time.Millisecond
	done := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		h.Export(w, r)
	}))
	srv.Config.WriteTimeout = 100 * time.Millisecond
	srv.Start()
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	body := `{"identifier": "sam@example.com", "all_tenants": true}`
	_, err = fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: engine\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	require.NoError(t, err)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler still holds the answer 5 s after its 200 ms write deadline")
	}
}

// The slots the handler is built with reach the sweep, so tenants run at
// once. The barrier releases only once two exporters run together.
func TestDSARExport_AllTenantsSweepRunsTenantsAtOnceWithinItsSlots(t *testing.T) {
	e := &sweepExporter{barrier: 2, timeout: 2 * time.Second}
	h := sweepHandler(t, e, compliance.NewTenantSlots(2))

	rec := httptest.NewRecorder()
	h.Export(rec, exportReq(t, map[string]any{
		"identifier":  "sam@example.com",
		"all_tenants": true,
	}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 2, e.peak)
}
