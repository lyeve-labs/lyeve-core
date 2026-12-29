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
	adminPool, dsn := testdb.OwnServer(t, "mysql") // it sets a global variable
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

	ctx := context.Background()
	exec := func(stmt string) {
		t.Helper()
		_, err := adminPool.SQLDB().ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}

	warnings := bootWarnings(t, pool)
	require.Len(t, warnings, 1, "boot warning")
	assert.Equal(t, grant, warnings[0]["grant"])
	assert.Equal(t, db.DatabaseUserDocs, warnings[0]["docs"])
	assert.Contains(t, warnings[0]["msg"], "one backslash before the underscore")

	// A server privilege held on every database opens none of them.
	exec("GRANT PROCESS, REPLICATION CLIENT ON *.* TO " + user)
	assert.Len(t, bootWarnings(t, pool), 1, "boot warning for a user with server privileges only")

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
	assert.Contains(t, errs[0]["msg"], "one backslash before the underscore")

	exec(grant)
	assert.Empty(t, bootWarnings(t, pool), "boot warning once granted")
	applyOnce(t, pool, tenancy, false)
	assert.Empty(t, bootWarnings(t, adminPool), "boot warning for a user with global rights")

	// With partial_revokes on, the server reads the pattern literally, so the
	// grant above covers no tenant database and the per-name grant is named.
	exec("SET GLOBAL partial_revokes = ON")
	t.Cleanup(func() { _, _ = adminPool.SQLDB().ExecContext(ctx, "SET GLOBAL partial_revokes = OFF") })
	warnings = bootWarnings(t, pool)
	require.Len(t, warnings, 1, "boot warning under partial_revokes")
	assert.Equal(t, "GRANT ALL ON `tenant_<slug>`.* TO "+user, warnings[0]["grant"])

	runLog.Reset()
	slug = uniqueSlug("literal")
	applyOnce(t, pool, tenancy, true)
	errs = logRecords(t, &runLog, "ERROR")
	require.Len(t, errs, 1, "error under partial_revokes")
	assert.Equal(t, "GRANT ALL ON `tenant_"+slug+"`.* TO "+user, errs[0]["grant"])
}

// bootWarnings runs the boot check on pool and returns the warnings it logged.
func bootWarnings(t *testing.T, pool db.DB) []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	db.WarnTenantDatabaseGrant(context.Background(), pool, slog.New(slog.NewJSONHandler(&buf, nil)))
	return logRecords(t, &buf, "WARN")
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
