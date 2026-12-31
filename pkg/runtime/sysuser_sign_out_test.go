package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugintest"
)

// The erasure signs the subject out before any eraser runs, and erases the
// account only once every other eraser has succeeded. Signing out ends every
// session and keeps the account's address, which the other owners resolve
// the subject by on the next run.
func TestSysUserEraser_EndSessionsSignsOutAndKeepsTheAccount(t *testing.T) {
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		ctx := context.Background()
		wrapped := &revokingHost{Host: host}
		eraser := newSysUserEraser(wrapped)
		q := host.Querier(ctx)

		id := uuid.New()
		email := "signout-" + uuid.NewString()[:8] + "@example.com"
		_, err := q.Exec(ctx,
			`INSERT INTO sys_users (id, email, password_hash, token_version) VALUES ($1, $2, $3, 1)`,
			id, email, "hashed")
		require.NoError(t, err)

		require.NoError(t, eraser.EndSessions(ctx, id.String()))

		row, err := q.QueryRow(ctx, `SELECT token_version, disabled, email, password_hash FROM sys_users WHERE id = $1`, id)
		require.NoError(t, err)
		var tv int
		var disabled bool
		var gotEmail, hash string
		require.NoError(t, row.Scan(&tv, &disabled, &gotEmail, &hash))
		assert.Equal(t, 2, tv, "every access token issued before is rejected")
		assert.True(t, disabled, "every sign-in refuses the account")
		assert.Equal(t, []string{id.String()}, wrapped.revoked, "the refresh tokens are revoked")
		assert.Equal(t, email, gotEmail, "the account keeps its address until it is erased")
		assert.Equal(t, "hashed", hash)
	})
}

// unanswerableHold is a legal hold check that cannot answer for one subject.
type unanswerableHold struct{ subject string }

func (h unanswerableHold) SubjectHolds(_ context.Context, identifier string) ([]compliance.HoldRef, error) {
	if identifier == h.subject {
		return nil, errors.New("hold store is down")
	}
	return nil, nil
}

// An erasure asks whether another account that holds one of the subject's
// addresses is under a legal hold. When nobody can answer, it erases nothing,
// so it must not lock the subject out either.
func TestSubjectErasure_AnUnreadableHoldOnAnotherAccountLocksNobody(t *testing.T) {
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		ctx := context.Background()
		q := host.Querier(ctx)
		reset := func() {
			compliance.ResetHoldChecker()
			compliance.ResetSubjectErasers()
		}
		reset()
		t.Cleanup(reset)

		shared := "shared-" + uuid.NewString()[:8] + "@example.com"
		account := func(tenant, email, provider string) string {
			id := uuid.New()
			_, err := q.Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, provider_email, tenant_id, token_version) VALUES ($1, $2, '', $3, $4, 1)`,
				id, email, provider, tenant)
			require.NoError(t, err)
			return id.String()
		}
		subject := account("acme", shared, "")
		other := account("globex", "other-"+uuid.NewString()[:8]+"@example.com", shared)
		compliance.RegisterSubjectEraser(newSysUserEraser(host))
		compliance.RegisterHoldChecker(unanswerableHold{subject: other})

		_, err := compliance.RunSubjectErasureWithHolds(ctx, subject)
		require.ErrorIs(t, err, compliance.ErrSubjectAddressesUnresolved)
		assert.NotErrorIs(t, err, compliance.ErrSubjectLocked)

		row, err := q.QueryRow(ctx, `SELECT token_version, disabled FROM sys_users WHERE id = $1`, uuid.MustParse(subject))
		require.NoError(t, err)
		var version int
		var disabled bool
		require.NoError(t, row.Scan(&version, &disabled))
		assert.False(t, disabled, "the account is locked although nothing was erased")
		assert.Equal(t, 1, version, "the subject was signed out although nothing was erased")
	})
}
