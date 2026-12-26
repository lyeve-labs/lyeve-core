//go:build !mutest

package db_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
)

// Every request through a trusted issuer runs this, and the account read that
// decides whether the roles changed is not made twice.
func TestUserStore_EnsureExternalUser_ReadsTheAccountOnceBeforeAChange(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		counter := &countingDB{DB: pool}
		users := db.NewUserStore(counter)
		id := uuid.New()
		before, err := users.EnsureExternalUser(ctx, id, id.String()+"@roles.example", "!EXTERNAL_ISSUER!", []string{"editor"}, "agency")
		require.NoError(t, err)

		counter.reset()
		after, err := users.EnsureExternalUser(ctx, id, id.String()+"@roles.example", "!EXTERNAL_ISSUER!", []string{"viewer"}, "agency")
		require.NoError(t, err)
		assert.Equal(t, before.TokenVersion+1, after.TokenVersion)
		assert.Equal(t, 2, counter.queryCalls+counter.queryRowCalls, "one read before the write and one after")
		assert.Equal(t, 1, counter.execCalls)
	})
}
