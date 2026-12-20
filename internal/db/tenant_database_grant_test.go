//go:build !mutest

package db_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// MySQL answers a user with no right on a database with access denied even
// when the database does not exist, so a user holding rights on the engine's
// database alone fails every request for a tenant. The failure stays, because
// access denied cannot tell a missing database from a forbidden one. What the
// operator gets is the grant that ends it, once at boot and once per tenant
// at run time rather than once per request.
func TestMySQLTenancy_RestrictedUserNamesTheTenantGrant(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mysql") {
		t.Skip("CI_DIALECT != mysql")
	}
	adminPool, dsn := testdb.MySQLWithDSN(t)
	database := currentDatabase(t, adminPool)
	name := rightsAccountName()
	user := "'" + name + "'@'%'"
	pool := openAs(t, adminPool, dsn, name, rightsAccount{
		create: []string{
			"CREATE USER " + user + " IDENTIFIED BY '" + rightsPassword + "'",
			"GRANT ALL ON `" + database + "`.* TO " + user,
		},
		drop: []string{"DROP USER IF EXISTS " + user},
	}, database)
	grant := "GRANT ALL ON `tenant\\_%`.* TO " + user

	var bootLog bytes.Buffer
	db.WarnTenantDatabaseGrant(context.Background(), pool, slog.New(slog.NewJSONHandler(&bootLog, nil)))
	warnings := logRecords(t, &bootLog, "WARN")
	require.Len(t, warnings, 1, "boot warning")
	assert.Equal(t, grant, warnings[0]["grant"])
	assert.Equal(t, db.DatabaseUserDocs, warnings[0]["docs"])

	var runLog bytes.Buffer
	slug := uniqueSlug("denied")
	tenancy := &db.MySQLDatabaseTenancy{
		TenantIDFunc: func(context.Context) string { return slug },
		DefaultDB:    database,
		Logger:       slog.New(slog.NewJSONHandler(&runLog, nil)),
	}
	for range 3 {
		applyOnce(t, pool, tenancy, true)
	}
	errs := logRecords(t, &runLog, "ERROR")
	require.Len(t, errs, 1, "one error for the tenant, not one per request")
	assert.Equal(t, grant, errs[0]["grant"])
	assert.Equal(t, slug, errs[0]["tenant"])

	_, err := adminPool.SQLDB().ExecContext(context.Background(), grant)
	require.NoError(t, err)
	bootLog.Reset()
	db.WarnTenantDatabaseGrant(context.Background(), pool, slog.New(slog.NewJSONHandler(&bootLog, nil)))
	assert.Empty(t, logRecords(t, &bootLog, "WARN"), "boot warning once granted")
	applyOnce(t, pool, tenancy, false)

	bootLog.Reset()
	db.WarnTenantDatabaseGrant(context.Background(), adminPool, slog.New(slog.NewJSONHandler(&bootLog, nil)))
	assert.Empty(t, logRecords(t, &bootLog, "WARN"), "boot warning for a user with global rights")
}

// applyOnce applies tenancy on a fresh connection and checks whether it was
// refused.
func applyOnce(t *testing.T, pool db.DB, tenancy db.Tenancy, refused bool) {
	t.Helper()
	ctx := context.Background()
	conn, err := pool.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	err = tenancy.Apply(ctx, conn)
	if refused {
		require.Error(t, err)
		assert.Contains(t, err.Error(), "1044")
		return
	}
	require.NoError(t, err)
}

// logRecords returns the JSON log records at level.
func logRecords(t *testing.T, buf *bytes.Buffer, level string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec), line)
		if rec["level"] == level {
			out = append(out, rec)
		}
	}
	return out
}
