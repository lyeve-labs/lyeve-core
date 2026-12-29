package runtime

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugintest"
)

// Two admins in two tenants have each saved a plugin's configuration, and the
// second has also saved one in the first tenant, as a super admin acting there
// does. Erasing the first admin removes their id from the row they saved and
// leaves the second admin's rows and every configuration as they were.
func TestSysUserEraser_ClearsPluginConfigAuthor(t *testing.T) {
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		ctx := context.Background()
		q := host.Querier(ctx)
		acme, globex := "acme-"+uuid.NewString()[:8], "globex-"+uuid.NewString()[:8]
		erased, kept := uuid.New(), uuid.New()
		address := "author-" + uuid.NewString()[:8] + "@example.com"

		for _, u := range []struct {
			id      uuid.UUID
			address string
			tenant  string
		}{
			{erased, address, acme},
			{kept, "kept-" + uuid.NewString()[:8] + "@example.com", globex},
		} {
			_, err := q.Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, tenant_id) VALUES ($1, $2, $3, $4)`,
				u.id.String(), u.address, "hashed", u.tenant)
			require.NoError(t, err)
		}

		upsert := db.PluginConfigUpsertSQL(host.Dialect())
		rows := []struct {
			tenant, plugin string
			author         uuid.UUID
		}{
			{acme, "alpha", erased},
			{acme, "beta", kept},
			{globex, "alpha", kept},
		}
		for _, r := range rows {
			_, err := q.Exec(ctx, upsert, r.tenant, r.plugin, `{"level":"info"}`, r.author.String())
			require.NoError(t, err)
		}

		n, err := newSysUserEraser(host).EraseSubject(ctx, address)
		require.NoError(t, err)
		require.EqualValues(t, 2, n, "the account and the one configuration row it saved")

		count := func(where string, args ...any) int {
			t.Helper()
			row, err := q.QueryRow(ctx,
				`SELECT COUNT(*) FROM sys_plugin_config WHERE tenant_id = $1 AND plugin_name = $2 AND `+where, args...)
			require.NoError(t, err)
			var c int
			require.NoError(t, row.Scan(&c))
			return c
		}
		require.Equal(t, 1, count("updated_by IS NULL", acme, "alpha"), "the erased admin's id is cleared")
		require.Equal(t, 1, count("config IS NOT NULL", acme, "alpha"), "the configuration row stays")
		require.Equal(t, 1, count("updated_by = $3", acme, "beta", kept.String()), "the other admin's row in the same tenant is untouched")
		require.Equal(t, 1, count("updated_by = $3", globex, "alpha", kept.String()), "the other tenant's row is untouched")
	})
}
