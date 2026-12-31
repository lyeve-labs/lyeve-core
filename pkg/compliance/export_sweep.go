package compliance

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// TenantScopeFunc binds ctx to a single tenant and returns a cleanup the caller
// must run. It matches core.TenancyConnProvider.AcquireTenantConn, which is the
// engine's own scoping path: on MySQL and MSSQL the tenant lives in a separate
// database, so scoping by setting a context value alone leaves the query
// pointed at the wrong one.
type TenantScopeFunc func(ctx context.Context, tenant string) (context.Context, func(), error)

// TenantLister enumerates every tenant slug on the install. It is supplied by
// the caller rather than read here, so this package cannot widen its own scope.
type TenantLister func(ctx context.Context) ([]string, error)

// ExportScope records what a bundle actually covered. It is always populated,
// because the failure this exists to prevent is a partial bundle that reads as
// a whole one.
type ExportScope struct {
	// Mode is "tenant" for a single-tenant export or "all_tenants" for a sweep.
	Mode string `json:"mode"`

	// Tenants lists the tenants the export actually reached.
	Tenants []string `json:"tenants"`

	// Requested is how many tenants the export had to cover: the ones it was
	// asked for and each other one the subject has an account in or is a
	// member of. Covered is
	// how many it reached. They differ when a tenant could not be scoped or
	// was not asked for, which makes the bundle incomplete.
	Requested int `json:"tenants_requested"`
	Covered   int `json:"tenants_covered"`
}

// TenantExport is one tenant's slice of a swept bundle.
type TenantExport struct {
	Tenant  string         `json:"tenant"`
	Plugins map[string]any `json:"plugins"`
	Summary ExportSummary  `json:"summary"`
	Errors  []ExportError  `json:"errors"`
}

// RunSubjectExportAcrossTenants runs the full exporter set once per tenant and
// returns the results keyed by tenant.
//
// The results are deliberately NOT merged into one flat bundle. An identifier
// like an email address is not unique across tenants: the same address can
// belong to different people in two tenants, so merging them produces a bundle
// that hands one controller another person's records, which is a breach rather
// than a complete answer. Keyed by tenant, a controller can see which tenant
// each row came from and decide what belongs in their response.
//
// MatchedTenants on the result names every tenant that returned data. More than
// one is the case a caller has to look at before releasing the bundle.
//
// The caller is responsible for the super_admin gate and for deciding which
// tenants to pass. This function does not enumerate them, so it cannot be
// tricked into widening its own scope.
//
// The subject's addresses are resolved once, before the first tenant, as in
// RunSubjectExport.
//
// It visits one tenant at a time. RunSubjectExportAcrossTenantsConcurrently
// is the same sweep over several tenants at once.
func RunSubjectExportAcrossTenants(
	ctx context.Context,
	identifier string,
	tenants []string,
	scope TenantScopeFunc,
) (*SubjectExportResult, error) {
	return RunSubjectExportAcrossTenantsConcurrently(ctx, identifier, tenants, scope, nil)
}

// TenantSlots bounds how many tenants every cross-tenant export in the
// process reads at once. Sweeps that run together share one, so two sweeps
// hold no more pooled connections than one does.
type TenantSlots struct{ c chan struct{} }

// NewTenantSlots returns slots for n tenants at once, at least one.
func NewTenantSlots(n int) *TenantSlots {
	return &TenantSlots{c: make(chan struct{}, max(1, n))}
}

func (s *TenantSlots) size() int {
	if s == nil {
		return 1
	}
	return cap(s.c)
}

// acquire waits for a slot, and reports false when ctx ends first. Nil slots
// never wait, because a sweep without them runs one tenant at a time.
func (s *TenantSlots) acquire(ctx context.Context) bool {
	if s == nil {
		return true
	}
	select {
	case s.c <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *TenantSlots) release() {
	if s != nil {
		<-s.c
	}
}

// exporterPanic carries a worker's panic to the caller with the worker's
// stack, which names the exporter's frame. The stack recovered on the caller
// ends at the sweep.
type exporterPanic struct {
	value any
	stack []byte
}

func (p *exporterPanic) String() string {
	return fmt.Sprintf("%v\n\n%s", p.value, p.stack)
}

// RunSubjectExportAcrossTenantsConcurrently is RunSubjectExportAcrossTenants
// with as many tenants exported at once as slots allows, counting every sweep
// that shares them. The bundle is the one the
// serial sweep builds, in the order tenants lists them.
//
// Each tenant runs on the context scope returns for it. Without a scope every
// tenant shares ctx, and a request context can pin one connection that is not
// safe for concurrent use, so the sweep then runs one tenant at a time.
//
// When ctx ends the sweep starts no further tenant and returns ctx's error
// with no bundle, because a bundle the sweep cut short would read as a whole
// one.
func RunSubjectExportAcrossTenantsConcurrently(
	ctx context.Context,
	identifier string,
	tenants []string,
	scope TenantScopeFunc,
	slots *TenantSlots,
) (*SubjectExportResult, error) {
	identifier = canonicalSubject(identifier)
	ctx, err := resolveExportAddresses(ctx, identifier)
	if err != nil {
		return nil, err
	}

	if scope == nil {
		slots = nil
	}
	// A nil entry is a tenant that could not be scoped.
	exports := make([]*TenantExport, len(tenants))
	export := func(i int) {
		if !slots.acquire(ctx) {
			return
		}
		defer slots.release()
		exports[i] = exportTenant(ctx, identifier, tenants[i], scope)
	}
	next := make(chan int)
	// A panic in an exporter closes stop, so no further tenant starts and the
	// feeder never waits on the worker that stopped. The panic is raised
	// again on the caller's goroutine once every worker has stopped,
	// where the request's recovery handles it as it did when the sweep ran
	// there. Left on a worker it would end the process.
	stop := make(chan struct{})
	var stopOnce sync.Once
	var panicked *exporterPanic
	var wg sync.WaitGroup
	for range min(slots.size(), len(tenants)) {
		wg.Go(func() {
			defer func() {
				if p := recover(); p != nil {
					stack := debug.Stack()
					stopOnce.Do(func() {
						panicked = &exporterPanic{value: p, stack: stack}
						close(stop)
					})
				}
			}()
			for i := range next {
				if ctx.Err() != nil || isClosed(stop) {
					continue
				}
				export(i)
			}
		})
	}
feed:
	for i := range tenants {
		if ctx.Err() != nil || isClosed(stop) {
			break
		}
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		case <-stop:
			break feed
		}
	}
	close(next)
	wg.Wait()
	if panicked != nil {
		panic(panicked)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("subject export across tenants: %w", err)
	}

	result := &SubjectExportResult{
		Identifier: identifier,
		Plugins:    map[string]any{},
		Errors:     []ExportError{},
		Tenants:    map[string]*TenantExport{},
		Scope: ExportScope{
			Mode:      "all_tenants",
			Tenants:   []string{},
			Requested: len(tenants),
		},
	}
	for i, tenant := range tenants {
		per := exports[i]
		if per == nil {
			// A tenant that cannot be scoped is data the bundle is missing,
			// not a tenant with no data. Recorded so Incomplete is true and
			// the gap is nameable.
			result.Errors = append(result.Errors, ExportError{
				Index: -1,
				Error: "tenant could not be scoped: " + tenant,
			})
			continue
		}
		result.Tenants[tenant] = per
		result.Scope.Tenants = append(result.Scope.Tenants, tenant)
		result.Scope.Covered++

		result.Summary.TotalRecords += per.Summary.TotalRecords
		result.Summary.PluginsQueried += per.Summary.PluginsQueried
		result.Summary.PluginsWithData += per.Summary.PluginsWithData
		result.Errors = append(result.Errors, per.Errors...)

		if per.Summary.TotalRecords > 0 {
			result.MatchedTenants = append(result.MatchedTenants, tenant)
		}
	}

	noteUnreadTenants(ctx, result, tenants)
	result.Errors = append(result.Errors, exportGaps(ctx)...)

	// Incomplete covers both ways a bundle can be short: some data was not
	// read, or a tenant was never reached.
	//
	// The coverage half adds nothing while every skip above also records an
	// error, and no test can reach it on its own. It is kept as the
	// invariant rather than the mechanism: a later skip path that forgets to
	// record an error would otherwise report a short sweep as whole.
	result.Incomplete = len(result.Errors) > 0 || result.Scope.Covered < result.Scope.Requested

	return result, nil
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// exportTenant runs every exporter in one tenant, on a context scope binds to
// it. It returns nil when the tenant cannot be scoped.
func exportTenant(ctx context.Context, identifier, tenant string, scope TenantScopeFunc) *TenantExport {
	tctx := ctx
	cleanup := func() {}
	if scope != nil {
		bound, done, err := scope(ctx, tenant)
		if err != nil {
			slog.ErrorContext(core.LogContextAbout(ctx, tenant), "subject export: tenant could not be scoped",
				"tenant", tenant, "err", err)
			return nil
		}
		tctx, cleanup = bound, done
	}
	defer cleanup()
	per := runExportersInto(core.WithTenantID(tctx, tenant), identifier)
	per.Tenant = tenant
	return per
}

// resolveExportAddresses returns ctx carrying the subject's addresses, read
// from the accounts and the declared address sources as an erasure reads them.
// An exporter that keeps rows under an address then lists what the erasure
// would reach, and what a legal hold on somebody in another tenant keeps from
// it. A set that cannot be read is not guessed at, because a bundle
// built on part of it would leave out rows and still read as complete.
func resolveExportAddresses(ctx context.Context, identifier string) (context.Context, error) {
	resolved, err := resolveSubjectAddresses(ctx, identifier, globalEraserRegistry.Erasers(), false)
	if err != nil {
		slog.ErrorContext(ctx, "subject_addresses_unresolved",
			"subject_ref", subjectRef(identifier),
			"err", err,
		)
		return ctx, fmt.Errorf("%w: %w", ErrSubjectAddressesUnresolved, err)
	}
	return resolved, nil
}

// runExportersInto runs every registered exporter against one already-scoped
// context. It is the per-tenant half of the sweep and the body RunSubjectExport
// uses for the single-tenant case, so the two cannot drift.
func runExportersInto(ctx context.Context, identifier string) *TenantExport {
	exporters := globalExporterRegistry.Exporters()
	runs := make([]exportRun, len(exporters))
	for i, e := range exporters {
		runs[i] = exportRun{index: i, exporter: e}
	}
	out, _ := runExporters(ctx, identifier, runs)
	return out
}

// exportRun is one exporter to call, with its position in the registry and
// the section it answers for. The section is empty on the routes that export
// everything, which name no section.
type exportRun struct {
	index    int
	section  string
	exporter SubjectExporter
}

// runExporters calls each exporter of runs against one already-scoped
// context, and reports the keys each named section put in the bundle.
func runExporters(ctx context.Context, identifier string, runs []exportRun) (*TenantExport, map[string][]string) {
	out := &TenantExport{
		Plugins: map[string]any{},
		Errors:  []ExportError{},
	}
	keys := map[string][]string{}

	for _, run := range runs {
		i := run.index
		data, err := run.exporter.ExportSubject(ctx, identifier)
		if err != nil {
			// The identifier is the personal data the request is about, and a
			// stored log line outlives the bundle, so the line names the
			// subject by the digest the erasure lines use.
			slog.ErrorContext(ctx, "subject_export_failed",
				"exporter_index", i,
				"export_section", run.section,
				"subject_ref", subjectRef(identifier),
				"err", err,
			)
			out.Errors = append(out.Errors, ExportError{
				Index:   i,
				Section: run.section,
				Error:   "export failed for plugin",
			})
			continue
		}
		out.Summary.PluginsQueried++
		if data == nil {
			continue
		}
		out.Summary.PluginsWithData++
		out.Summary.TotalRecords += countRows(data)
		for key, val := range data {
			if _, taken := out.Plugins[key]; taken {
				qualified := fmt.Sprintf("%s_%d", key, i)
				slog.WarnContext(ctx, "subject export section name collision",
					"section", key, "kept_as", qualified, "exporter_index", i)
				key = qualified
			}
			out.Plugins[key] = val
			if run.section != "" {
				keys[run.section] = append(keys[run.section], key)
			}
		}
	}
	return out, keys
}
