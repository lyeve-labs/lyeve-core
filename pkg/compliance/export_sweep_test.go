package compliance

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tenantScopedExporter answers from a per-tenant table, reading the tenant from
// the context exactly as the real exporters do.
type tenantScopedExporter struct {
	section string
	rows    map[string][]map[string]any // tenant -> rows
	failFor map[string]bool             // tenant -> return an error
}

func (e *tenantScopedExporter) ExportSubject(ctx context.Context, identifier string) (map[string]any, error) {
	tenant := core.TenantIDFromCtx(ctx)
	if e.failFor[tenant] {
		return nil, errors.New("boom")
	}
	rows, ok := e.rows[tenant]
	if !ok || len(rows) == 0 {
		return nil, nil
	}
	return map[string]any{e.section: rows}, nil
}

// passthroughScope stands in for AcquireTenantConn. The real one also rebinds
// the database connection, which is what makes MySQL and MSSQL work. The
// context value is the part a unit test can observe.
func passthroughScope(ctx context.Context, tenant string) (context.Context, func(), error) {
	return ctx, func() {}, nil
}

func resetRegistry(t *testing.T) {
	t.Helper()
	globalExporterRegistry = &SubjectExporterRegistry{}
}

func TestRunSubjectExportAcrossTenants_KeepsEachTenantsRowsApart(t *testing.T) {
	resetRegistry(t)
	RegisterSubjectExporter(&tenantScopedExporter{
		section: "example",
		rows: map[string][]map[string]any{
			"acme":   {{"to": "sam@example.com", "subject": "acme invoice"}},
			"globex": {{"to": "sam@example.com", "subject": "globex welcome"}},
		},
	})

	res, err := RunSubjectExportAcrossTenants(context.Background(),
		"sam@example.com", []string{"acme", "globex"}, passthroughScope)
	require.NoError(t, err)

	// The rows must not be merged. A flat bundle here would hand one
	// controller the other tenant's row for a person who may not be theirs.
	require.Len(t, res.Tenants, 2)
	assert.Equal(t, "acme invoice",
		res.Tenants["acme"].Plugins["example"].([]map[string]any)[0]["subject"])
	assert.Equal(t, "globex welcome",
		res.Tenants["globex"].Plugins["example"].([]map[string]any)[0]["subject"])
	assert.Empty(t, res.Plugins, "the flat bundle must stay empty for a sweep")
}

// The reason this option is dangerous, made visible instead of silent.
func TestRunSubjectExportAcrossTenants_FlagsAnIdentifierFoundInMoreThanOneTenant(t *testing.T) {
	resetRegistry(t)
	RegisterSubjectExporter(&tenantScopedExporter{
		section: "example",
		rows: map[string][]map[string]any{
			"acme":   {{"to": "sam@example.com"}},
			"globex": {{"to": "sam@example.com"}},
		},
	})

	res, err := RunSubjectExportAcrossTenants(context.Background(),
		"sam@example.com", []string{"acme", "globex"}, passthroughScope)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"acme", "globex"}, res.MatchedTenants,
		"both tenants matched, so the caller must be told this may be two people")
}

func TestRunSubjectExportAcrossTenants_DoesNotFlagASingleMatch(t *testing.T) {
	resetRegistry(t)
	RegisterSubjectExporter(&tenantScopedExporter{
		section: "example",
		rows:    map[string][]map[string]any{"acme": {{"to": "sam@example.com"}}},
	})

	res, err := RunSubjectExportAcrossTenants(context.Background(),
		"sam@example.com", []string{"acme", "globex"}, passthroughScope)
	require.NoError(t, err)
	assert.Equal(t, []string{"acme"}, res.MatchedTenants)
	assert.False(t, res.Incomplete, "every tenant was reached and nothing failed")
}

// A bundle that is short must not say it is whole.
func TestRunSubjectExportAcrossTenants_ATenantItCouldNotReachMakesTheBundleIncomplete(t *testing.T) {
	resetRegistry(t)
	RegisterSubjectExporter(&tenantScopedExporter{
		section: "example",
		rows:    map[string][]map[string]any{"acme": {{"to": "sam@example.com"}}},
	})

	failing := func(ctx context.Context, tenant string) (context.Context, func(), error) {
		if tenant == "globex" {
			return nil, nil, errors.New("database unreachable")
		}
		return ctx, func() {}, nil
	}

	res, err := RunSubjectExportAcrossTenants(context.Background(),
		"sam@example.com", []string{"acme", "globex"}, failing)
	require.NoError(t, err)

	assert.True(t, res.Incomplete, "a tenant that was never reached is missing data")
	assert.Equal(t, 2, res.Scope.Requested)
	assert.Equal(t, 1, res.Scope.Covered)
	assert.Equal(t, []string{"acme"}, res.Scope.Tenants)
	require.Len(t, res.Errors, 1)
	assert.Contains(t, res.Errors[0].Error, "globex")
}

func TestRunSubjectExportAcrossTenants_AnExporterFailureMakesTheBundleIncomplete(t *testing.T) {
	resetRegistry(t)
	RegisterSubjectExporter(&tenantScopedExporter{
		section: "example",
		rows:    map[string][]map[string]any{"acme": {{"to": "sam@example.com"}}},
		failFor: map[string]bool{"globex": true},
	})

	res, err := RunSubjectExportAcrossTenants(context.Background(),
		"sam@example.com", []string{"acme", "globex"}, passthroughScope)
	require.NoError(t, err)
	assert.True(t, res.Incomplete)
	assert.Equal(t, 2, res.Scope.Covered, "the tenant was reached; its exporter failed")
}

// A single-tenant export must say which tenant it covered. Without this a
// bundle cannot be checked against the scope it was meant to have.
func TestRunSubjectExport_ReportsTheTenantItCovered(t *testing.T) {
	resetRegistry(t)
	RegisterSubjectExporter(&tenantScopedExporter{
		section: "example",
		rows:    map[string][]map[string]any{"acme": {{"to": "sam@example.com"}}},
	})

	ctx := core.WithTenantID(context.Background(), "acme")
	res, err := RunSubjectExport(ctx, "sam@example.com")
	require.NoError(t, err)
	assert.Equal(t, "tenant", res.Scope.Mode)
	assert.Equal(t, []string{"acme"}, res.Scope.Tenants)
	assert.Equal(t, 1, res.Summary.TotalRecords)
}

// cancelingExporter counts the tenants it is called in and cancels the sweep's
// context in the tenant named by cancelIn, as a client that leaves does. The
// tenant named by waitIn returns only once the context has ended.
type cancelingExporter struct {
	mu       sync.Mutex
	visited  []string
	cancelIn string
	waitIn   string
	cancel   context.CancelFunc
}

func (e *cancelingExporter) ExportSubject(ctx context.Context, identifier string) (map[string]any, error) {
	tenant := core.TenantIDFromCtx(ctx)
	e.mu.Lock()
	e.visited = append(e.visited, tenant)
	e.mu.Unlock()
	if tenant == e.cancelIn {
		e.cancel()
	}
	if tenant == e.waitIn {
		<-ctx.Done()
	}
	return map[string]any{"example": []map[string]any{{"tenant": tenant}}}, nil
}

// A client that leaves mid-sweep ends the sweep. The tenants after it are
// never visited, and no bundle comes back to be answered as a whole one.
func TestRunSubjectExportAcrossTenants_StopsWhenTheContextEnds(t *testing.T) {
	resetRegistry(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exporter := &cancelingExporter{cancelIn: "t2", cancel: cancel}
	RegisterSubjectExporter(exporter)

	tenants := []string{"t1", "t2", "t3", "t4", "t5", "t6"}
	res, err := RunSubjectExportAcrossTenants(ctx, "sam@example.com", tenants, passthroughScope)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, res, "a sweep the context cut short returns no bundle")
	assert.Equal(t, []string{"t1", "t2"}, exporter.visited)
}

// slowExporter records how many tenants run at once. With a barrier set,
// each call waits until that many calls are running together, or until the
// barrier's timeout passes.
type slowExporter struct {
	mu       sync.Mutex
	running  int
	peak     int
	panicFor string

	barrier int
	timeout time.Duration
	arrived int
	release chan struct{}
}

func (e *slowExporter) ExportSubject(ctx context.Context, identifier string) (map[string]any, error) {
	tenant := core.TenantIDFromCtx(ctx)
	if tenant == e.panicFor {
		panic("exporter failed in " + tenant)
	}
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
	if e.barrier > 0 {
		select {
		case <-release:
		case <-time.After(e.timeout):
		}
	}
	time.Sleep(time.Millisecond)
	e.mu.Lock()
	e.running--
	e.mu.Unlock()
	return map[string]any{"example": []map[string]any{{"tenant": tenant}}}, nil
}

// The concurrent sweep keeps to its bound, and builds the serial sweep's
// bundle in the order the tenants were given.
func TestRunSubjectExportAcrossTenantsConcurrently_MatchesTheSerialSweepWithinItsBound(t *testing.T) {
	resetRegistry(t)
	exporter := &slowExporter{}
	RegisterSubjectExporter(exporter)
	tenants := []string{"t9", "t1", "t8", "t2", "t7", "t3", "t6", "t4", "t5", "t0"}

	serial, err := RunSubjectExportAcrossTenants(context.Background(), "sam@example.com", tenants, passthroughScope)
	require.NoError(t, err)
	assert.Equal(t, 1, exporter.peak)

	resetRegistry(t)
	exporter = &slowExporter{barrier: 2, timeout: 5 * time.Second}
	RegisterSubjectExporter(exporter)
	concurrent, err := RunSubjectExportAcrossTenantsConcurrently(context.Background(), "sam@example.com", tenants, passthroughScope, NewTenantSlots(3))
	require.NoError(t, err)
	assert.LessOrEqual(t, exporter.peak, 3)
	assert.GreaterOrEqual(t, exporter.peak, 2, "tenants ran at once")
	assert.Equal(t, tenants, concurrent.Scope.Tenants)
	assert.Equal(t, tenants, concurrent.MatchedTenants)
	assert.Equal(t, serial, concurrent)
}

// Two sweeps that run together share one set of slots, so together they read
// no more tenants at once than one sweep may. The barrier releases only once
// three tenants run at once, which the slots never allow.
func TestRunSubjectExportAcrossTenantsConcurrently_SweepsShareTheirSlots(t *testing.T) {
	resetRegistry(t)
	exporter := &slowExporter{barrier: 3, timeout: 100 * time.Millisecond}
	RegisterSubjectExporter(exporter)
	slots := NewTenantSlots(2)

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			_, err := RunSubjectExportAcrossTenantsConcurrently(context.Background(), "sam@example.com",
				[]string{"t1", "t2", "t3"}, passthroughScope, slots)
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	assert.LessOrEqual(t, exporter.peak, 2)
}

// Without a scope every tenant shares the caller's context, which can pin one
// connection, so the sweep runs one tenant at a time whatever it was asked.
func TestRunSubjectExportAcrossTenantsConcurrently_RunsOneAtATimeWithoutAScope(t *testing.T) {
	resetRegistry(t)
	exporter := &slowExporter{}
	RegisterSubjectExporter(exporter)

	_, err := RunSubjectExportAcrossTenantsConcurrently(context.Background(), "sam@example.com",
		[]string{"t1", "t2", "t3", "t4"}, nil, NewTenantSlots(4))
	require.NoError(t, err)
	assert.Equal(t, 1, exporter.peak)
}

// A concurrent sweep stops too. The tenants running when the context ends
// finish, and no tenant after them starts. t1 holds one worker until the
// cancellation, so t2 runs on the other. A worker that took t1 but had not
// started it when t2 canceled skips it.
func TestRunSubjectExportAcrossTenantsConcurrently_StopsWhenTheContextEnds(t *testing.T) {
	resetRegistry(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exporter := &cancelingExporter{cancelIn: "t2", waitIn: "t1", cancel: cancel}
	RegisterSubjectExporter(exporter)

	tenants := []string{"t1", "t2", "t3", "t4", "t5", "t6", "t7", "t8"}
	res, err := RunSubjectExportAcrossTenantsConcurrently(ctx, "sam@example.com", tenants, passthroughScope, NewTenantSlots(2))
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, res)
	assert.Contains(t, exporter.visited, "t2")
	assert.Subset(t, []string{"t1", "t2"}, exporter.visited)
}

// panickingExporter panics in t1 and holds t2 until that panic has happened,
// recording every tenant it is called in.
type panickingExporter struct {
	mu         sync.Mutex
	visited    []string
	panicking  chan struct{}
	afterPanic time.Duration
}

func (e *panickingExporter) ExportSubject(ctx context.Context, identifier string) (map[string]any, error) {
	tenant := core.TenantIDFromCtx(ctx)
	e.mu.Lock()
	e.visited = append(e.visited, tenant)
	e.mu.Unlock()
	switch tenant {
	case "t1":
		close(e.panicking)
		panic("exporter failed in t1")
	case "t2":
		<-e.panicking
		time.Sleep(e.afterPanic)
	}
	return nil, nil
}

// An exporter that panics on a worker reaches the caller, where the request's
// recovery handles it, rather than ending the process. The value names the
// worker's frame. t2 holds the other worker until 50 ms after t1 panicked, so
// that worker is free while t3 to t8 remain, and the stop channel keeps it
// from taking them. The worker's check and the feeder's each stop it alone.
func TestRunSubjectExportAcrossTenantsConcurrently_RaisesAnExporterPanicOnTheCaller(t *testing.T) {
	resetRegistry(t)
	exporter := &panickingExporter{panicking: make(chan struct{}), afterPanic: 50 * time.Millisecond}
	RegisterSubjectExporter(exporter)
	tenants := []string{"t1", "t2", "t3", "t4", "t5", "t6", "t7", "t8"}

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = RunSubjectExportAcrossTenantsConcurrently(context.Background(), "sam@example.com",
			tenants, passthroughScope, NewTenantSlots(2))
	}()
	require.NotNil(t, recovered)
	text := fmt.Sprint(recovered)
	assert.Contains(t, text, "exporter failed in t1")
	assert.Contains(t, text, "(*panickingExporter).ExportSubject", "the value carries the worker's stack")
	assert.Contains(t, exporter.visited, "t1")
	assert.Subset(t, []string{"t1", "t2"}, exporter.visited, "no tenant starts after the panic")
}

// allPanicExporter panics in every tenant, after a pause long enough for the
// sweep to be waiting to hand out the next tenant.
type allPanicExporter struct{}

func (allPanicExporter) ExportSubject(ctx context.Context, identifier string) (map[string]any, error) {
	time.Sleep(20 * time.Millisecond)
	panic("exporter failed in " + core.TenantIDFromCtx(ctx))
}

// When every worker panics, no worker is left to take the next tenant, so the
// sweep stops handing them out instead of waiting for good.
func TestRunSubjectExportAcrossTenantsConcurrently_EndsWhenEveryWorkerPanics(t *testing.T) {
	resetRegistry(t)
	RegisterSubjectExporter(allPanicExporter{})

	recovered := make(chan any, 1)
	go func() {
		defer func() { recovered <- recover() }()
		_, _ = RunSubjectExportAcrossTenantsConcurrently(context.Background(), "sam@example.com",
			[]string{"t1", "t2", "t3", "t4"}, passthroughScope, NewTenantSlots(2))
	}()
	select {
	case p := <-recovered:
		assert.Contains(t, fmt.Sprint(p), "exporter failed in t")
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep still waits 5 s after both workers panicked")
	}
}
