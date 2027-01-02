package runtime

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugintest"
)

// mailRows is a plugin that keeps rows under an address, per tenant.
type mailRows struct {
	left   map[compliance.SubjectAddress]bool
	awaits bool
}

func (m *mailRows) EraserName() string { return "mail" }

func (m *mailRows) EraseSubject(ctx context.Context, identifier string) (int64, error) {
	m.awaits = compliance.ErasureAwaitsHold(ctx)
	var n int64
	for _, a := range compliance.SubjectAddresses(ctx, identifier) {
		if m.left[a] {
			delete(m.left, a)
			n++
		}
	}
	return n, nil
}

type holdsOn map[string]bool

func (h holdsOn) SubjectHolds(_ context.Context, name string) ([]compliance.HoldRef, error) {
	if h[name] {
		return []compliance.HoldRef{{ID: "h-1"}}, nil
	}
	return nil, nil
}

// An erasure that kept rows because of a hold on somebody else erased the
// account all the same. Nothing named the address after that, so the repeat
// found no row and read as complete while the rows stayed.
func TestSysUserEraser_RepeatAfterAHoldOnAnotherAccountFinishes(t *testing.T) {
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		ctx := core.WithTenantID(context.Background(), "acme")
		q := host.Querier(ctx)
		reset := func() {
			compliance.ResetHoldChecker()
			compliance.ResetSubjectErasers()
		}
		t.Cleanup(reset)

		type record struct{ anonymized, disabled, pending bool }
		read := func(t *testing.T, id uuid.UUID) (r record) {
			t.Helper()
			row, err := q.QueryRow(ctx, `SELECT anonymized, disabled, CASE WHEN erasure_pending_at IS NULL THEN 0 ELSE 1 END FROM sys_users WHERE id = $1`, id)
			require.NoError(t, err)
			require.NoError(t, row.Scan(&r.anonymized, &r.disabled, &r.pending))
			return r
		}

		for _, tc := range []struct {
			name, held string
			erased     bool
		}{
			{"the account's own address", "own", false},
			{"an address a plugin keeps for the account", "linked", false},
			{"an address an erased account of the tenant left", "own", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reset()
				tag := uuid.NewString()[:8]
				at := func(local string) string { return local + "-" + tag + "@example.com" }
				account := func(tenant, email, provider string) uuid.UUID {
					id := uuid.New()
					_, err := q.Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, provider_email, tenant_id) VALUES ($1, $2, '', $3, $4)`, id, email, provider, tenant)
					require.NoError(t, err)
					return id
				}
				subject := account("acme", at("other"), at("own"))
				holder := compliance.SubjectAccount{Tenant: "globex", Addresses: []string{at(tc.held)}}
				if tc.erased {
					holder.ID, holder.Tenant = uuid.NewString(), "acme"
				} else {
					holder.ID = account("globex", at("visitor"), at(tc.held)).String()
				}

				kept := compliance.SubjectAddress{Address: at(tc.held), Tenant: "acme"}
				theirs := compliance.SubjectAddress{Address: at(tc.held), Tenant: "globex"}
				mail := &mailRows{left: map[compliance.SubjectAddress]bool{
					{Address: at("other"), Tenant: "acme"}:  true,
					{Address: at("own"), Tenant: "acme"}:    true,
					{Address: at("linked"), Tenant: "acme"}: true,
					theirs:                                  true,
				}}
				linked := true
				compliance.RegisterSubjectEraser(newSysUserEraser(host))
				compliance.RegisterSubjectEraser(mail)
				compliance.RegisterSubjectEraser(compliance.NewDeclaredEraser("links", host, compliance.SubjectErasure{
					Tables: []string{"sys_users"},
					Final:  true,
					Addresses: func(_ context.Context, _ core.Host, id string) ([]string, error) {
						if linked && id == subject.String() {
							return []string{at("linked")}, nil
						}
						return nil, nil
					},
					Holders: func(_ context.Context, _ core.Host, tenant, address string) ([]compliance.SubjectAccount, error) {
						if (tenant == "" || tenant == holder.Tenant) && address == at(tc.held) {
							return []compliance.SubjectAccount{holder}, nil
						}
						return nil, nil
					},
					Erase: func(context.Context, core.Host, string) (int64, error) {
						linked = false
						return 1, nil
					},
				}))

				compliance.RegisterHoldChecker(holdsOn{holder.ID: true})
				res, err := compliance.RunSubjectErasureWithHolds(ctx, subject.String())
				require.ErrorIs(t, err, compliance.ErrErasureAwaitsHold)
				assert.Empty(t, res.Holds, "the hold is not on the subject")
				assert.Equal(t, 1, res.AwaitingHold)
				assert.Zero(t, res.Shared)
				assert.Len(t, res.Failed, 2, "the account and the plugin that keeps its address wait")
				assert.True(t, mail.awaits)
				assert.Equal(t, map[compliance.SubjectAddress]bool{kept: true, theirs: true}, mail.left, "the rest is erased at once")
				assert.True(t, linked)
				assert.Equal(t, record{disabled: true, pending: true}, read(t, subject))

				compliance.RegisterHoldChecker(holdsOn{})
				res, err = compliance.RunSubjectErasureWithHolds(ctx, subject.String())
				require.NoError(t, err)
				assert.Empty(t, res.Failed)
				assert.Zero(t, res.AwaitingHold)
				assert.False(t, mail.awaits)
				assert.Equal(t, map[compliance.SubjectAddress]bool{theirs: true}, mail.left, "the repeat reaches the kept row and leaves the other account's")
				assert.False(t, linked)
				assert.True(t, read(t, subject).anonymized)
				if !tc.erased {
					assert.Equal(t, record{}, read(t, uuid.MustParse(holder.ID)))
				}
			})
		}
	})
}
