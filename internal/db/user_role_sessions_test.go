package db_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
)

// A session carries the roles it was signed with. Changed roles move the
// version every session is held to, and saving the same ones ends nothing.
func TestUserStore_UpdateRoles_EndsSessionsOnAChange(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		users := db.NewUserStore(pool)
		u, err := users.Create(ctx, uuid.NewString()+"@roles.example", "$2a$10$placeholderhashXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX", []string{"editor", "viewer"}, "agency")
		require.NoError(t, err)

		same, err := users.UpdateRoles(ctx, u.ID, []string{"viewer", "editor"})
		require.NoError(t, err)
		assert.Equal(t, u.TokenVersion, same.TokenVersion, "no role changed, so no session ends")

		less, err := users.UpdateRoles(ctx, u.ID, []string{"viewer"})
		require.NoError(t, err)
		assert.Equal(t, []string{"viewer"}, less.Roles)
		assert.Equal(t, u.TokenVersion+1, less.TokenVersion)

		// A trusted issuer's token is refused when it predates this time, and
		// the token that brings new roles always does.
		at, err := users.SessionsRevokedAt(ctx, u.ID)
		require.NoError(t, err)
		assert.Nil(t, at)

		_, err = users.UpdateRoles(ctx, uuid.New(), []string{"viewer"})
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
}
