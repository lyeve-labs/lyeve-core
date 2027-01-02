//go:build !mutest

package httpx_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// Text that is no date, or no id, is refused on every try, so the request that
// carries it answers 422. Each server names the refusal by its own number, and
// SQL Server uses another one for a DATETIME column than for a DATE.
func TestStoreStatusFor_RefusedDateIs422(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, name := range []string{"postgres", "mysql", "mssql"} {
		t.Run(name, func(t *testing.T) {
			if !testdb.ShouldTest(name) {
				t.Skipf("CI_DIALECT != %s", name)
			}
			var pool db.DB
			columns := map[string]string{"day": "DATE", "at": "TIMESTAMPTZ", "ref": "UUID"}
			switch name {
			case "mysql":
				pool = testdb.MySQL(t)
				columns = map[string]string{"day": "DATE", "at": "DATETIME(6)"}
			case "mssql":
				pool = testdb.MSSQL(t)
				columns = map[string]string{"day": "DATE", "at": "DATETIME2(7)", "legacy": "DATETIME", "ref": "UNIQUEIDENTIFIER"}
			default:
				pool = testdb.Postgres(t)
			}
			ctx := context.Background()
			for column, kind := range columns {
				table := "refused_" + column
				_, err := pool.Exec(ctx, `CREATE TABLE `+table+` (id INT, value `+kind+`)`)
				require.NoError(t, err)
				t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP TABLE `+table) })
				_, err = pool.Exec(ctx, `INSERT INTO `+table+` (id) VALUES (1)`)
				require.NoError(t, err)

				for _, text := range []string{"hello", "2026-13-45"} {
					for _, stmt := range []string{
						`INSERT INTO ` + table + ` (value) VALUES ($1)`,
						`UPDATE ` + table + ` SET value = $1 WHERE id = 1`,
					} {
						_, err := pool.Exec(ctx, stmt, text)
						require.Error(t, err, "%s with %q", stmt, text)
						assert.Equal(t, http.StatusUnprocessableEntity, httpx.StoreStatusFor(err), "%s with %q: %v", stmt, text, err)
					}
				}
			}
		})
	}
}
