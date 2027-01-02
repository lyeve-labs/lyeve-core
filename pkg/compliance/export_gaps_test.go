package compliance_test

import (
	"context"
	"errors"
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

// memberResolver is the account resolver of an install whose accounts are
// members of further tenants. The engine reads those from a plugin's reader.
type memberResolver struct {
	compliance.SubjectAccountResolver
	tenants map[string][]string
	err     error
	asked   *int
}

func (memberResolver) EraseSubject(context.Context, string) (int64, error) { return 0, nil }

func (m memberResolver) SubjectMemberships(_ context.Context, accountID string) ([]string, error) {
	if m.asked != nil {
		*m.asked++
	}
	return m.tenants[accountID], m.err
}

// An account can act in a tenant it is not at home in, and leaves rows there.
// The erasure reaches them, and an export of the home tenant read as complete.
func TestSubjectExports_NameTheMembershipTenantsTheyDidNotRead(t *testing.T) {
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		ctx := context.Background()
		acme := core.WithTenantID(ctx, "acme")
		id := uuid.New()
		address := "ida-" + id.String()[:8] + "@example.com"
		_, err := host.Querier(ctx).Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, tenant_id) VALUES ($1, $2, '', 'acme')`, id, address)
		require.NoError(t, err)
		accounts := plugintest.SubjectAccounts(host).(compliance.SubjectAccountResolver)
		own := []string{compliance.EngineExportSection}

		exports := map[string]func() (*compliance.SubjectExportResult, error){
			"by id":      func() (*compliance.SubjectExportResult, error) { return compliance.RunSubjectExport(acme, id.String()) },
			"by address": func() (*compliance.SubjectExportResult, error) { return compliance.RunSubjectExport(acme, address) },
			"a sweep of one tenant": func() (*compliance.SubjectExportResult, error) {
				return compliance.RunSubjectExportAcrossTenants(ctx, id.String(), []string{"acme"}, nil)
			},
			"the person's own": func() (*compliance.SubjectExportResult, error) {
				res, err := compliance.RunSubjectExportSections(acme, id.String(), own)
				if err != nil {
					return nil, err
				}
				return res.SubjectExportResult, nil
			},
		}
		register := func(t *testing.T, m memberResolver) {
			t.Helper()
			cleanExportRegistries(t)
			m.SubjectAccountResolver = accounts
			compliance.RegisterSubjectEraser(m)
			compliance.RegisterSubjectExporterAs(compliance.EngineExportSection, &addressExporter{})
		}

		t.Run("a second tenant is named once", func(t *testing.T) {
			// The home tenant and a repeated one in another case add nothing.
			register(t, memberResolver{tenants: map[string][]string{id.String(): {"ACME", "globex", "Globex"}}})
			for name, export := range exports {
				res, err := export()
				require.NoError(t, err, name)
				assert.True(t, res.Incomplete, name)
				require.Len(t, res.Errors, 1, name)
				assert.Contains(t, res.Errors[0].Error, "member of a tenant this export did not read: globex", name)
				assert.Equal(t, 2, res.Scope.Requested, name)
				assert.Equal(t, 1, res.Scope.Covered, name)
			}
			res, err := compliance.RunSubjectExportAcrossTenants(ctx, id.String(), []string{"acme", "globex"}, nil)
			require.NoError(t, err)
			assert.False(t, res.Incomplete, "%v", res.Errors)
		})

		t.Run("no membership adds nothing", func(t *testing.T) {
			register(t, memberResolver{})
			for name, export := range exports {
				res, err := export()
				require.NoError(t, err, name)
				assert.False(t, res.Incomplete, "%s: %v", name, res.Errors)
			}
		})

		t.Run("a reader that fails is a gap", func(t *testing.T) {
			register(t, memberResolver{err: errors.New("pq: relation is locked")})
			for name, export := range exports {
				res, err := export()
				require.NoError(t, err, name)
				assert.True(t, res.Incomplete, name)
				assert.Contains(t, errorTexts(res), "could not be read", name)
				assert.NotContains(t, errorTexts(res), "locked", "%s: driver text stays in the log", name)
			}
		})
	})
}

// The memberships of a deleted account stay, so its id still says which tenants
// hold the person's rows. An address says nothing once the account is gone.
func TestRunSubjectExport_NamesTheMembershipTenantsOfADeletedAccount(t *testing.T) {
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		cleanExportRegistries(t)
		ctx := context.Background()
		acme := core.WithTenantID(ctx, "acme")
		id := uuid.New()
		address := "ida-" + id.String()[:8] + "@example.com"
		_, err := host.Querier(ctx).Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, tenant_id) VALUES ($1, $2, '', 'acme')`, id, address)
		require.NoError(t, err)
		_, err = host.Querier(ctx).Exec(ctx, `DELETE FROM sys_users WHERE id = $1`, id)
		require.NoError(t, err)
		asked := 0
		compliance.RegisterSubjectEraser(memberResolver{
			SubjectAccountResolver: plugintest.SubjectAccounts(host).(compliance.SubjectAccountResolver),
			tenants:                map[string][]string{id.String(): {"globex"}},
			asked:                  &asked,
		})

		res, err := compliance.RunSubjectExport(acme, strings.ToUpper(id.String()))
		require.NoError(t, err)
		assert.True(t, res.Incomplete)
		assert.Contains(t, errorTexts(res), "member of a tenant this export did not read: globex")
		assert.Equal(t, 1, asked)

		res, err = compliance.RunSubjectExport(acme, address)
		require.NoError(t, err)
		assert.False(t, res.Incomplete, "%v", res.Errors)
		assert.Equal(t, 1, asked, "an address is no account id")
	})
}

// An erasure follows the account id into every tenant without knowing the
// memberships, so a reader that is down must not reach it or its hold check.
func TestRunSubjectErasure_NeverAsksForMemberships(t *testing.T) {
	cleanExportRegistries(t)
	// Without a checker the hold check answers before it resolves anybody.
	holds := &holdsNobody{}
	compliance.RegisterHoldChecker(holds)
	t.Cleanup(compliance.ResetHoldChecker)
	id := uuid.NewString()
	asked := 0
	compliance.RegisterSubjectEraser(memberResolver{
		SubjectAccountResolver: fixedAccounts{{ID: id, Tenant: "acme", Addresses: []string{"lee@example.com"}}},
		err:                    errors.New("store is down"),
		asked:                  &asked,
	})
	_, err := compliance.RunSubjectErasure(context.Background(), id)
	require.NoError(t, err)
	_, err = compliance.CheckSubjectHolds(context.Background(), id)
	require.NoError(t, err)
	assert.Contains(t, holds.asked, "lee@example.com", "the hold check resolved the account")
	assert.Zero(t, asked)

	_, err = compliance.RunSubjectExport(core.WithTenantID(context.Background(), "acme"), id)
	require.NoError(t, err)
	assert.Equal(t, 1, asked, "an export asks once for each account")
}

// holdsNobody keeps the names it was asked about and holds none of them.
type holdsNobody struct{ asked []string }

func (h *holdsNobody) SubjectHolds(_ context.Context, identifier string) ([]compliance.HoldRef, error) {
	h.asked = append(h.asked, identifier)
	return nil, nil
}

// fixedAccounts resolves every identifier to the same accounts.
type fixedAccounts []compliance.SubjectAccount

func (f fixedAccounts) SubjectAccounts(context.Context, string) ([]compliance.SubjectAccount, error) {
	return f, nil
}
