package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A client cannot work out which tenant a request acts in: the engine
// resolves it from the token, a super admin's X-Tenant-ID or the address.
// A console that offers accounts for a write the engine accepts only from
// that tenant reads it here.
func TestMe_NamesTheTenantTheRequestActsIn(t *testing.T) {
	rg := newTokenRig(t)
	me := func(t *testing.T, bearer string, header map[string]string) string {
		t.Helper()
		rec := rg.do(tokenCall{method: http.MethodGet, path: "/api/admin/auth/me", bearer: bearer, header: header})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var out struct {
			TenantID *string `json:"tenant_id"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		require.NotNil(t, out.TenantID, "no tenant_id in %s", rec.Body.String())
		return *out.TenantID
	}

	t.Run("an account acts in its home tenant", func(t *testing.T) {
		_, session := rg.userIn("acme", "admin")
		assert.Equal(t, "acme", me(t, session, nil))
	})

	t.Run("a super admin acts in the tenant it names", func(t *testing.T) {
		_, session := rg.userIn("", "super_admin")
		assert.Equal(t, "globex", me(t, session, map[string]string{"X-Tenant-ID": "globex"}))
	})
}
