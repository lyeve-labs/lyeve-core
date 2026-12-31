package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/internal/testhost"
	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugintest"
)

func TestUsersHandler_DeleteKeepsAHeldAccount_Postgres(t *testing.T) {
	testDeleteKeepsAHeldAccount(t, testdb.Postgres(t))
}

func TestUsersHandler_DeleteKeepsAHeldAccount_MySQL(t *testing.T) {
	testDeleteKeepsAHeldAccount(t, testdb.MySQL(t))
}

func TestUsersHandler_DeleteKeepsAHeldAccount_MSSQL(t *testing.T) {
	testDeleteKeepsAHeldAccount(t, testdb.MSSQL(t))
}

// unreadableHolds is a hold checker whose store is down.
type unreadableHolds struct{}

func (unreadableHolds) SubjectHolds(context.Context, string) ([]compliance.HoldRef, error) {
	return nil, errors.New("retention store is down")
}

// A hold can know a person by address alone, and the account's record is what
// ties that address to what they wrote. The delete took the record away, so
// the next prune asked by account id, found no hold and deleted the history.
func testDeleteKeepsAHeldAccount(t *testing.T, pool db.DB) {
	t.Helper()
	ctx := context.Background()
	compliance.ResetSubjectErasers()
	t.Cleanup(compliance.ResetSubjectErasers)
	compliance.ResetHoldChecker()
	t.Cleanup(compliance.ResetHoldChecker)
	compliance.RegisterSubjectEraser(plugintest.SubjectAccounts(testhost.New(pool)))

	id, email := uuid.New(), "held-"+uuid.NewString()[:8]+"@example.com"
	_, err := pool.Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, tenant_id) VALUES ($1, $2, 'x', 'acme')`, id, email)
	require.NoError(t, err)

	h := NewUsersHandler(db.NewUserStore(pool))
	remove := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodDelete, "/api/admin/users/"+id.String(), nil)
		r = r.WithContext(context.WithValue(r.Context(), core.ClaimsKey, &core.AuthClaims{UserID: uuid.NewString(), Roles: []string{"super_admin"}}))
		rr := httptest.NewRecorder()
		h.Delete(rr, chiCtx(r, map[string]string{"id": id.String()}))
		return rr
	}

	compliance.RegisterHoldChecker(namedHolds{email: "h-1"})
	rr := remove()
	assert.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "litigation", "the answer repeats the hold's reason")
	holds, err := compliance.CheckRetentionHolds(ctx, id.String())
	require.NoError(t, err)
	assert.Len(t, holds, 1, "a prune no longer finds the hold on the address")

	// LYEVE_GDPR_HOLD_CHECK is about erasure requests, and a delete is none.
	t.Setenv("LYEVE_GDPR_HOLD_CHECK", "proceed")
	compliance.RegisterHoldChecker(unreadableHolds{})
	rr = remove()
	assert.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "retention store")

	compliance.RegisterHoldChecker(namedHolds{})
	rr = remove()
	assert.Equal(t, http.StatusNoContent, rr.Code, "the hold is released: %s", rr.Body.String())
}
