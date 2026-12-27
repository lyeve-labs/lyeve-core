package enginehost

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
)

// The signer refuses on the roles the session would carry, so a home
// membership decides over the row in both directions.
func TestSignSessionToken_RefusesAMemberOnlyAccount(t *testing.T) {
	member := []string{core.RoleSiteMember}
	cases := []struct {
		name       string
		row        []string
		membership []string // nil: no membership at home
		signs      []string // nil: refused
	}{
		{name: "the row holds only the member role", row: member},
		{name: "a home membership leaves only the member role", row: []string{"editor"}, membership: member},
		{name: "editor beside the member role", row: []string{core.RoleSiteMember, "editor"}, signs: []string{core.RoleSiteMember, "editor"}},
		{name: "a home membership adds editor", row: member, membership: []string{"editor"}, signs: []string{"editor"}},
		{name: "a custom role named member", row: []string{"member"}, signs: []string{"member"}},
	}
	for _, d := range []struct {
		name string
		pool func(*testing.T) db.DB
	}{{"postgres", testdb.Postgres}, {"mysql", testdb.MySQL}, {"mssql", testdb.MSSQL}} {
		t.Run(d.name, func(t *testing.T) {
			if !testdb.ShouldTest(d.name) {
				t.Skipf("CI_DIALECT != %s", d.name)
			}
			pool := d.pool(t)
			users := db.NewUserStore(pool)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					ctx := context.Background()
					u, err := users.Create(ctx, "signer-"+uuid.NewString()[:8]+"@example.com", "x", tc.row, "acme")
					require.NoError(t, err)
					host := &engineHost{
						cfg:   &config.Config{JWTSecret: jwtTestSecret, JWTExpirySecs: 3600},
						pool:  pool,
						rawDB: pool.SQLDB(),
					}
					members := homeMembers{t: t, byTenant: map[string][]string{}}
					if tc.membership != nil {
						members.byTenant["acme"] = tc.membership
					}
					host.SetAdminSeatMembers(members)

					// The caller claims more than the account holds.
					token, err := host.SignSessionToken(ctx, u.ID, u.Email, []string{"admin"})
					if tc.signs == nil {
						require.ErrorIs(t, err, core.ErrAccountInactive)
						assert.Empty(t, token)
						return
					}
					require.NoError(t, err)
					claims, err := security.ParseJWT(jwtTestSecret, token)
					require.NoError(t, err)
					assert.ElementsMatch(t, tc.signs, claims.Roles)
				})
			}
		})
	}
}
