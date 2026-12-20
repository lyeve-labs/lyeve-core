//go:build !mutest

package db_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// rightsPassword is the password of every account these tests create.
const rightsPassword = "Rights-Probe-7q"

// rightsAccount is the setup for one account: the statements that create it
// with the database's name filled in, the statements that drop it, and the
// rights the warning names, empty for none.
type rightsAccount struct {
	create []string
	drop   []string
	rights string
}

// rightsDialects opens a database as its administrator and describes an
// account holding a right beyond that database, and one holding rights on
// it alone, for each dialect.
var rightsDialects = []struct {
	name     string
	open     func(*testing.T) (db.DB, string)
	accounts func(account, database string) (admin, restricted rightsAccount)
}{
	{"postgres", testdb.PostgresWithDSN, func(a, database string) (rightsAccount, rightsAccount) {
		drop := []string{"DROP OWNED BY " + a, "DROP ROLE IF EXISTS " + a}
		// A managed provider's admin is rarely a superuser, but it can
		// create roles.
		return rightsAccount{
			create: []string{"CREATE ROLE " + a + " LOGIN CREATEROLE PASSWORD '" + rightsPassword + "'"},
			drop:   drop, rights: "CREATEROLE",
		}, rightsAccount{
			create: []string{
				"CREATE ROLE " + a + " LOGIN PASSWORD '" + rightsPassword + "'",
				`GRANT CREATE ON DATABASE "` + database + `" TO ` + a,
			},
			drop: drop,
		}
	}},
	{"mysql", testdb.MySQLWithDSN, func(a, database string) (rightsAccount, rightsAccount) {
		user := "'" + a + "'@'%'"
		create := []string{
			"CREATE USER " + user + " IDENTIFIED BY '" + rightsPassword + "'",
			"GRANT ALL ON `" + database + "`.* TO " + user,
		}
		drop := []string{"DROP USER IF EXISTS " + user}
		return rightsAccount{
			create: append(append([]string{}, create...), "GRANT CREATE USER ON *.* TO "+user),
			drop:   drop, rights: "CREATE USER",
		}, rightsAccount{
			create: create,
			drop:   drop,
		}
	}},
	{"mssql", testdb.MSSQLWithDSN, func(a, _ string) (rightsAccount, rightsAccount) {
		login := []string{
			"CREATE LOGIN " + a + " WITH PASSWORD = '" + rightsPassword + "', CHECK_POLICY = OFF",
			"CREATE USER " + a + " FOR LOGIN " + a,
		}
		drop := []string{"DROP USER IF EXISTS " + a, "DROP LOGIN " + a}
		return rightsAccount{
			create: append(append([]string{}, login...), "ALTER SERVER ROLE sysadmin ADD MEMBER "+a),
			drop:   drop, rights: "sysadmin, CONTROL SERVER",
		}, rightsAccount{
			create: append(append([]string{}, login...), "ALTER ROLE db_owner ADD MEMBER "+a),
			drop:   drop,
		}
	}},
}

// The engine warns once when its database user holds a right beyond its own
// database, and stays quiet for a user that holds rights on that database
// alone. A read that fails stays quiet too, and never stops the boot.
func TestWarnAdminRights(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, d := range rightsDialects {
		t.Run(d.name, func(t *testing.T) {
			if !testdb.ShouldTest(d.name) {
				t.Skipf("CI_DIALECT != %s", d.name)
			}
			adminPool, dsn := d.open(t)
			database := currentDatabase(t, adminPool)

			cases := []struct {
				name   string
				admin  bool
				suffix string
			}{{"admin", true, ""}, {"restricted", false, ""}}
			if d.name == "mysql" {
				// MySQL reads the account as user@host, and a user name
				// may hold an @ of its own.
				cases = append(cases, struct {
					name   string
					admin  bool
					suffix string
				}{"admin named with an @", true, "@corp"})
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					name := rightsAccountName() + tc.suffix
					admin, restricted := d.accounts(name, database)
					acct := restricted
					if tc.admin {
						acct = admin
					}
					pool := openAs(t, adminPool, dsn, name, acct, database)

					warnings := warnAdminRights(t, context.Background(), pool)
					if acct.rights == "" {
						assert.Empty(t, warnings)
						return
					}
					require.Len(t, warnings, 1)
					assert.Equal(t, acct.rights, warnings[0]["rights"])
					assert.Equal(t, db.DatabaseUserDocs, warnings[0]["docs"])
					assert.Contains(t, warnings[0]["msg"], "a dedicated user")

					canceled, cancel := context.WithCancel(context.Background())
					cancel()
					assert.Empty(t, warnAdminRights(t, canceled, pool), "a read that failed")
				})
			}
		})
	}
}

// warnAdminRights runs the check and returns the warnings it logged.
func warnAdminRights(t *testing.T, ctx context.Context, pool db.DB) []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	db.WarnAdminRights(ctx, pool, slog.New(slog.NewJSONHandler(&buf, nil)))
	var warnings []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec), line)
		if rec["level"] == "WARN" {
			warnings = append(warnings, rec)
		}
	}
	return warnings
}

// currentDatabase names the database the pool is connected to.
func currentDatabase(t *testing.T, pool db.DB) string {
	t.Helper()
	query := "SELECT current_database()"
	switch pool.Engine() {
	case "mysql":
		query = "SELECT DATABASE()"
	case "mssql":
		query = "SELECT DB_NAME()"
	}
	var name string
	require.NoError(t, pool.SQLDB().QueryRowContext(context.Background(), query).Scan(&name))
	return name
}

// rightsAccountName names an account no other test on the shared server
// uses, since accounts belong to the server rather than to one database. It
// keeps room under MySQL's 32 characters for a suffix.
func rightsAccountName() string {
	return fmt.Sprintf("admin_rights_%d", time.Now().UnixNano()%1e12)
}

// openAs creates the account name through admin, connects to the database at
// dsn as it, and closes the pool and drops the account when the test ends.
func openAs(t *testing.T, admin db.DB, dsn, name string, acct rightsAccount, database string) db.DB {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range acct.create {
		_, err := admin.SQLDB().ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	var accountDSN string
	if admin.Engine() == "mysql" {
		cfg, err := mysql.ParseDSN(dsn)
		require.NoError(t, err)
		cfg.User, cfg.Passwd, cfg.DBName = name, rightsPassword, database
		accountDSN = cfg.FormatDSN()
	} else {
		u, err := url.Parse(dsn)
		require.NoError(t, err)
		u.User = url.UserPassword(name, rightsPassword)
		accountDSN = u.String()
	}
	pool, err := db.Connect(ctx, accountDSN, 2)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = pool.Close()
		for _, stmt := range acct.drop {
			_, _ = admin.SQLDB().ExecContext(ctx, stmt) // best effort: the test database is dropped after
		}
	})
	return pool
}
