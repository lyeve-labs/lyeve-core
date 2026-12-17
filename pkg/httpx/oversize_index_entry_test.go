//go:build !mutest

package httpx_test

import (
	"context"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// randomLetters answers n random ASCII letters. PostgreSQL compresses an
// index entry before it measures it, so a repeated letter would fit.
func randomLetters(n int) string {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	b := make([]byte, n)
	for i := range b {
		b[i] = letters[rand.IntN(len(letters))]
	}
	return string(b)
}

// A value too large for an index entry is refused by the database on every
// try, so the write is the caller's to fix and answers 422. A 503 would tell
// the client to retry a write that can never succeed.
//
// Each table is built the way a content table is: a tenant column, an
// indexed text column, and a unique index over the tenant and several text
// columns. PostgreSQL leaves keyed text unbounded, so a long value overflows
// its B-tree entry limit in either index. SQL Server bounds keyed text to 255
// characters of two bytes each, so four full columns overflow its 1,700 byte
// nonclustered key, whatever the characters. MySQL bounds keyed text to 255
// characters too, and it refuses an index that could overflow when the index
// is created, so the widest values it accepts write cleanly there.
func TestStoreStatusFor_OversizeIndexEntryIs422(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	// Each character takes three bytes in UTF-8 and two in UTF-16.
	wide := strings.Repeat(string(rune(0x4E2D)), 255)

	for _, name := range []string{"postgres", "mysql", "mssql"} {
		t.Run(name, func(t *testing.T) {
			if !testdb.ShouldTest(name) {
				t.Skipf("CI_DIALECT != %s", name)
			}
			var pool db.DB
			tenant, keyed := "VARCHAR(64)", "TEXT"
			members := []string{"a", "b", "c"}
			switch name {
			case "mysql":
				pool = testdb.MySQL(t)
				keyed = "VARCHAR(255)"
				members = []string{"a", "b"}
			case "mssql":
				pool = testdb.MSSQL(t)
				tenant, keyed = "NVARCHAR(64)", "NVARCHAR(255)"
				members = []string{"a", "b", "c", "d"}
			default:
				pool = testdb.Postgres(t)
			}
			ctx := context.Background()

			cols := []string{"tenant_id " + tenant + " NOT NULL", "title " + keyed}
			filled := make([]string, len(members))
			for i, m := range members {
				cols = append(cols, m+" "+keyed)
				filled[i] = m + " IS NOT NULL"
			}
			unique := `CREATE UNIQUE INDEX oversize_probe_members ON oversize_probe (tenant_id, ` +
				strings.Join(members, ", ") + `)`
			if name == "mssql" {
				unique += ` WHERE ` + strings.Join(filled, " AND ")
			}
			for _, stmt := range []string{
				`CREATE TABLE oversize_probe (` + strings.Join(cols, ", ") + `)`,
				`CREATE INDEX oversize_probe_title ON oversize_probe (tenant_id, title)`,
				unique,
			} {
				_, err := pool.Exec(ctx, stmt)
				require.NoError(t, err, stmt)
			}
			t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP TABLE oversize_probe`) })

			insertTitle := func(v string) error {
				_, err := pool.Exec(ctx, `INSERT INTO oversize_probe (tenant_id, title) VALUES ($1, $2)`, "acme", v)
				return err
			}
			insertMembers := func(value func() string) error {
				args := []any{"acme"}
				marks := []string{"$1"}
				for i := range members {
					args = append(args, value())
					marks = append(marks, "$"+string(rune('2'+i)))
				}
				_, err := pool.Exec(ctx, `INSERT INTO oversize_probe (tenant_id, `+strings.Join(members, ", ")+
					`) VALUES (`+strings.Join(marks, ", ")+`)`, args...)
				return err
			}

			var refused map[string]error
			switch name {
			case "postgres":
				refused = map[string]error{
					"indexed text":      insertTitle(randomLetters(3000)),
					"unique type index": insertMembers(func() string { return randomLetters(1000) }),
				}
			case "mssql":
				refused = map[string]error{
					"unique type index":           insertMembers(func() string { return randomLetters(255) }),
					"unique type index multibyte": insertMembers(func() string { return wide }),
				}
			case "mysql":
				require.NoError(t, insertTitle(wide), "indexed text at its bound")
				require.NoError(t, insertMembers(func() string { return wide }), "unique type index at its bound")
				return
			}

			for label, err := range refused {
				require.Error(t, err, label)
				assert.Equal(t, http.StatusUnprocessableEntity, httpx.StoreStatusFor(err), "%s: %v", label, err)
				assert.Equal(t, http.StatusUnprocessableEntity, httpx.StatusFor(err), "%s: %v", label, err)

				const msg = "failed to save content"
				w := httptest.NewRecorder()
				httpx.StoreError(w, httptest.NewRequest(http.MethodPost, "/api/content/articles", nil), err, msg)
				assert.Equal(t, http.StatusUnprocessableEntity, w.Code, label)
				assert.Contains(t, w.Body.String(), msg, label)
				assert.NotContains(t, w.Body.String(), "oversize_probe", "%s: driver text reached the response", label)
				assert.NotContains(t, w.Body.String(), "exceeds", "%s: driver text reached the response", label)
			}
		})
	}
}
