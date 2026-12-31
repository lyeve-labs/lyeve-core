package compliance

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// exportGaps returns an error entry for each part of the subject's data that
// a super admin's export knows it did not list although no exporter failed.
// It runs once per bundle, because neither answer depends on the tenant. It
// knows nothing of a running plugin that registers no exporter.
//
// A shared address is told without the address and without the account that
// holds it too: either would tell the reader about somebody else.
func exportGaps(ctx context.Context) []ExportError {
	var gaps []ExportError
	if sharedSubjectAddresses(ctx) > 0 {
		gaps = append(gaps, ExportError{
			Index: -1,
			Error: "some rows were left out because they cannot be told apart from another account's data",
		})
	}
	return append(gaps, stoppedPluginGaps(ctx)...)
}

// stoppedPluginGaps names each plugin that is not running and whose erased
// tables still hold rows. A declared erasure runs whether or not its plugin
// starts, and an exporter exists only once the plugin has started, so the
// erasure takes rows this export did not read. Nobody can say here whether
// one of them is the subject's. A set that cannot be read counts as a gap.
func stoppedPluginGaps(ctx context.Context) []ExportError {
	var gaps []ExportError
	named := map[string]bool{}
	for _, e := range globalEraserRegistry.Erasers() {
		d, ok := e.(*DeclaredEraser)
		if !ok || named[d.name] {
			continue
		}
		if _, running := resolveSection(nil, d.name); running {
			continue
		}
		left, err := d.holdsRows(ctx)
		if err != nil {
			slog.ErrorContext(ctx, "subject export: the tables of a plugin that is not running could not be read",
				"plugin", d.name, "err", err)
		}
		if left || err != nil {
			named[d.name] = true
			gaps = append(gaps, ExportError{
				Index:   -1,
				Section: d.name,
				Error:   "the " + d.name + " plugin is not running, so the rows it kept were not read",
			})
		}
	}
	return gaps
}

// holdsRows reports whether any table of the set holds a row, of any person
// and any tenant.
func (e *DeclaredEraser) holdsRows(ctx context.Context) (bool, error) {
	state, err := e.check(ctx)
	if err != nil || state == core.TableSetAbsent {
		return false, err
	}
	for _, table := range e.set.Tables() {
		query := `SELECT 1 FROM ` + table + ` LIMIT 1`
		if e.host.Dialect() == "mssql" {
			query = `SELECT TOP (1) 1 FROM ` + table
		}
		// lyeve:cross-tenant the tables of a declared erasure, asks only whether any row is left, because the set does not say which column holds the tenant
		found, err := e.anyRow(ctx, query)
		if found || err != nil {
			return found, err
		}
	}
	return false, nil
}

func (e *DeclaredEraser) anyRow(ctx context.Context, query string) (bool, error) {
	rows, err := e.host.Querier(ctx).Query(ctx, query)
	if err != nil {
		return false, fmt.Errorf("%s rows left: %w", e.name, err)
	}
	defer rows.Close()
	found := rows.Next()
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("%s rows left: %w", e.name, err)
	}
	return found, nil
}

type subjectTenantsKey struct{}

// unreadTenants returns the home tenants of the subject's accounts that read
// does not name. An erasure reaches the subject's rows there, so an export
// that did not read them is short. Rows a person left in any other tenant are
// not known here, whether they are a member of it or only visited it.
func unreadTenants(ctx context.Context, read []string) []string {
	homes, _ := ctx.Value(subjectTenantsKey{}).([]string)
	var unread []string
	for _, home := range homes {
		same := func(t string) bool { return strings.EqualFold(t, home) }
		if !slices.ContainsFunc(read, same) && !slices.ContainsFunc(unread, same) {
			unread = append(unread, home)
		}
	}
	return unread
}

// noteUnreadTenants adds to result an error and a requested tenant for each
// of the subject's tenants the export did not read.
func noteUnreadTenants(ctx context.Context, result *SubjectExportResult, read []string) {
	for _, tenant := range unreadTenants(ctx, read) {
		result.Scope.Requested++
		result.Errors = append(result.Errors, ExportError{
			Index: -1,
			Error: "the subject has an account in a tenant this export did not read: " + tenant,
		})
	}
}
