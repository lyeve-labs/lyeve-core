package compliance_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"

	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugintest"
)

// errorTexts joins what the bundle says is missing.
func errorTexts(res *compliance.SubjectExportResult) string {
	var out []string
	for _, e := range res.Errors {
		out = append(out, e.Error)
	}
	return strings.Join(out, "\n")
}

func cleanExportRegistries(t *testing.T) {
	t.Helper()
	reset := func() {
		compliance.ResetSubjectErasers()
		compliance.ResetSubjectExporters()
		compliance.SetExportSectionResolver(nil)
	}
	reset()
	t.Cleanup(reset)
}

// The erasure of a request reaches every tenant the subject has an account in,
// and an export reads one. An export run in another tenant held nothing and
// read as complete.
func TestRunSubjectExport_NamesTheTenantsItDidNotRead(t *testing.T) {
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		cleanExportRegistries(t)
		ctx := context.Background()
		address := "sam-" + uuid.NewString()[:8] + "@example.com"
		id := uuid.New()
		_, err := host.Querier(ctx).Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, tenant_id) VALUES ($1, $2, '', 'acme')`, id, address)
		require.NoError(t, err)
		compliance.RegisterSubjectEraser(plugintest.SubjectAccounts(host))

		for _, identifier := range []string{address, id.String()} {
			res, err := compliance.RunSubjectExport(core.WithTenantID(ctx, "globex"), identifier)
			require.NoError(t, err)
			assert.True(t, res.Incomplete)
			assert.Contains(t, errorTexts(res), "acme")
			assert.Equal(t, compliance.ExportScope{Mode: "tenant", Tenants: []string{"globex"}, Requested: 2, Covered: 1}, res.Scope)

			res, err = compliance.RunSubjectExport(core.WithTenantID(ctx, "acme"), identifier)
			require.NoError(t, err)
			assert.False(t, res.Incomplete, "%v", res.Errors)
			assert.Equal(t, 1, res.Scope.Requested)

			res, err = compliance.RunSubjectExportAcrossTenants(ctx, identifier, []string{"acme", "globex"}, nil)
			require.NoError(t, err)
			assert.False(t, res.Incomplete, "%v", res.Errors)

			res, err = compliance.RunSubjectExportAcrossTenants(ctx, identifier, []string{"globex"}, nil)
			require.NoError(t, err)
			assert.True(t, res.Incomplete, "the sweep was not handed the account's tenant")
		}
	})
}

// A person can be signed in to a tenant their account is not at home in. The
// export they run there reads that tenant alone and read as complete.
func TestRunSubjectExportSections_NamesTheHomeTenantItDidNotRead(t *testing.T) {
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		cleanExportRegistries(t)
		ctx := context.Background()
		id := uuid.New()
		_, err := host.Querier(ctx).Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, tenant_id) VALUES ($1, $2, '', 'acme')`,
			id, "kim-"+id.String()[:8]+"@example.com")
		require.NoError(t, err)
		compliance.RegisterSubjectEraser(plugintest.SubjectAccounts(host))
		compliance.RegisterSubjectExporterAs(compliance.EngineExportSection, &addressExporter{})
		own := []string{compliance.EngineExportSection}

		away, err := compliance.RunSubjectExportSections(core.WithTenantID(ctx, "globex"), id.String(), own)
		require.NoError(t, err)
		assert.True(t, away.Incomplete)
		assert.Contains(t, errorTexts(away.SubjectExportResult), "acme")
		assert.Equal(t, compliance.ExportScope{Mode: "tenant", Tenants: []string{"globex"}, Requested: 2, Covered: 1}, away.Scope)

		home, err := compliance.RunSubjectExportSections(core.WithTenantID(ctx, "acme"), id.String(), own)
		require.NoError(t, err)
		assert.False(t, home.Incomplete, "%v", home.Errors)
		assert.Equal(t, compliance.ExportScope{Mode: "tenant", Tenants: []string{"acme"}, Requested: 1, Covered: 1}, home.Scope)
	})
}

// An address another account of the tenant holds is left out of an export as
// it is left out of the erasure. The erasure said so and the export did not.
func TestSubjectExports_SayThatASharedAddressWasLeftOut(t *testing.T) {
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		cleanExportRegistries(t)
		ctx := core.WithTenantID(context.Background(), "acme")
		tag := uuid.NewString()[:8]
		shared := norm.NFC.String("jos\u00e9-" + tag + "@example.com")
		subject, other := uuid.New(), uuid.New()
		for id, provider := range map[uuid.UUID]string{subject: shared, other: norm.NFD.String(shared)} {
			_, err := host.Querier(ctx).Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, provider_email, tenant_id) VALUES ($1, $2, '', $3, 'acme')`,
				id, id.String()[:8]+"-"+tag+"@example.com", provider)
			require.NoError(t, err)
		}
		compliance.RegisterSubjectEraser(plugintest.SubjectAccounts(host))
		compliance.RegisterSubjectExporterAs(compliance.EngineExportSection, &addressExporter{})

		exports := map[string]func() (*compliance.SubjectExportResult, error){
			"one tenant": func() (*compliance.SubjectExportResult, error) {
				return compliance.RunSubjectExport(ctx, subject.String())
			},
			"every tenant": func() (*compliance.SubjectExportResult, error) {
				return compliance.RunSubjectExportAcrossTenants(ctx, subject.String(), []string{"acme", "globex"}, nil)
			},
		}
		for name, export := range exports {
			res, err := export()
			require.NoError(t, err, name)
			assert.True(t, res.Incomplete, name)
			require.Len(t, res.Errors, 1, "%s: told once", name)
			assert.NotContains(t, res.Errors[0].Error, "@", name)
			assert.NotContains(t, res.Errors[0].Error, other.String(), name)
		}
		own, err := compliance.RunSubjectExportSections(ctx, subject.String(), []string{compliance.EngineExportSection})
		require.NoError(t, err)
		assert.False(t, own.Incomplete, "a person's own export tells them of the other account: %v", own.Errors)

		_, err = host.Querier(ctx).Exec(ctx, `UPDATE sys_users SET provider_email = NULL WHERE id = $1`, other)
		require.NoError(t, err)
		for name, export := range exports {
			res, err := export()
			require.NoError(t, err, name)
			assert.False(t, res.Incomplete, "%s: %v", name, res.Errors)
		}
	})
}
