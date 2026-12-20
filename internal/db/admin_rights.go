package db

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// DatabaseUserDocs is the page that names the rights the engine's database
// user needs, and how to create such a user.
const DatabaseUserDocs = "https://lyeve.com/docs/deploy/database-user/"

// adminRightsReadLimit bounds the read, so a slow catalog never holds the boot.
const adminRightsReadLimit = 5 * time.Second

// adminRightsShown is how many rights the warning names before it counts the
// rest, because a MySQL root account holds dozens of global privileges.
const adminRightsShown = 5

// WarnAdminRights logs one warning when the pool's database user holds rights
// beyond its own database. A managed provider's admin account often passes
// the name check in config, so the engine asks the database what the account
// may do.
//
// It never stops the boot. A read that fails logs nothing, since an account
// refused the catalog cannot be told apart from a slow server and a guess
// would send the operator after a right the account may not hold.
func WarnAdminRights(ctx context.Context, pool DB, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, adminRightsReadLimit)
	defer cancel()
	rights, err := adminRights(ctx, pool)
	if err != nil || len(rights) == 0 {
		return
	}
	shown := strings.Join(rights[:min(len(rights), adminRightsShown)], ", ")
	if extra := len(rights) - adminRightsShown; extra > 0 {
		shown += fmt.Sprintf(" and %d more", extra)
	}
	logger.Warn("the database user holds rights beyond its own database, so connect as a dedicated user that holds rights on its own database only",
		"rights", shown, "docs", DatabaseUserDocs)
}

// adminRights names the server-wide rights the pool's user holds, or none.
//
// Postgres reads the role's attributes: a managed provider's admin is rarely
// a superuser but can create roles or databases, which reaches every other
// database on the server. MySQL reads every global privilege, since one
// granted ON *.* applies to every database. SQL Server reads the sysadmin
// role and CONTROL SERVER, which db_owner of one database holds neither of.
//
// It reads the account's own rights only. MySQL roles are not expanded, and
// Postgres membership in a SUPERUSER role, which SET ROLE reaches, is not
// followed, so a quiet boot is no proof of a narrow account.
func adminRights(ctx context.Context, pool DB) ([]string, error) {
	switch pool.Engine() {
	case "postgres":
		return postgresAdminRights(ctx, pool)
	case "mysql":
		return mysqlAdminRights(ctx, pool)
	case "mssql":
		return mssqlAdminRights(ctx, pool)
	default:
		return nil, nil
	}
}

func postgresAdminRights(ctx context.Context, pool DB) ([]string, error) {
	row, err := pool.QueryRow(ctx, `SELECT rolsuper, rolcreaterole, rolcreatedb FROM pg_roles WHERE rolname = current_user`)
	if err != nil {
		return nil, fmt.Errorf("read role attributes: %w", err)
	}
	var super, createRole, createDB bool
	if err := row.Scan(&super, &createRole, &createDB); err != nil {
		return nil, fmt.Errorf("read role attributes: %w", err)
	}
	var rights []string
	for _, r := range []struct {
		held bool
		name string
	}{{super, "SUPERUSER"}, {createRole, "CREATEROLE"}, {createDB, "CREATEDB"}} {
		if r.held {
			rights = append(rights, r.name)
		}
	}
	return rights, nil
}

// mysqlGrantee is the pool's account as the privilege views name a grantee.
// CURRENT_USER() reads user@host, and the views read 'user'@'host'. A host
// never holds an @ but a user name may, so the split is at the last one.
const mysqlGrantee = `CONCAT('''',
	LEFT(CURRENT_USER(), CHAR_LENGTH(CURRENT_USER()) - CHAR_LENGTH(SUBSTRING_INDEX(CURRENT_USER(), '@', -1)) - 1),
	'''@''', SUBSTRING_INDEX(CURRENT_USER(), '@', -1), '''')`

func mysqlAdminRights(ctx context.Context, pool DB) ([]string, error) {
	// USAGE is the row every account has, meaning no privilege.
	rows, err := pool.Query(ctx, `SELECT PRIVILEGE_TYPE FROM information_schema.USER_PRIVILEGES
		WHERE GRANTEE = `+mysqlGrantee+`
		AND PRIVILEGE_TYPE <> 'USAGE'
		ORDER BY PRIVILEGE_TYPE`)
	if err != nil {
		return nil, fmt.Errorf("read global privileges: %w", err)
	}
	defer rows.Close()
	var rights []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("read global privileges: %w", err)
		}
		rights = append(rights, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read global privileges: %w", err)
	}
	return rights, nil
}

func mssqlAdminRights(ctx context.Context, pool DB) ([]string, error) {
	// Both functions answer NULL where they cannot tell, which is no right.
	row, err := pool.QueryRow(ctx, `SELECT COALESCE(IS_SRVROLEMEMBER('sysadmin'), 0), COALESCE(HAS_PERMS_BY_NAME(NULL, NULL, 'CONTROL SERVER'), 0)`)
	if err != nil {
		return nil, fmt.Errorf("read server rights: %w", err)
	}
	var sysadmin, control int
	if err := row.Scan(&sysadmin, &control); err != nil {
		return nil, fmt.Errorf("read server rights: %w", err)
	}
	var rights []string
	if sysadmin == 1 {
		rights = append(rights, "sysadmin")
	}
	if control == 1 {
		rights = append(rights, "CONTROL SERVER")
	}
	return rights, nil
}

// mysqlTenantPattern is the grant pattern that covers every tenant database.
// The backslash makes the underscore literal, so the pattern holds one.
const mysqlTenantPattern = "`tenant\\_%`"

// mysqlPatternHint ends a message that carries the pattern grant. A JSON log
// line doubles the backslash, and a grant pasted with two covers no tenant.
const mysqlPatternHint = "with one backslash before the underscore, as the docs page shows"

// mysqlDatabaseAccess lists the privileges that let an account open a
// database, as MySQL checks a USE. PROCESS, REPLICATION CLIENT and the other
// server privileges are left out, because none of them does.
const mysqlDatabaseAccess = `('SELECT', 'INSERT', 'UPDATE', 'DELETE', 'CREATE', 'DROP',
	'REFERENCES', 'INDEX', 'ALTER', 'CREATE TEMPORARY TABLES', 'LOCK TABLES',
	'EXECUTE', 'CREATE VIEW', 'SHOW VIEW', 'CREATE ROUTINE', 'ALTER ROUTINE',
	'EVENT', 'TRIGGER')`

// mysqlTenantGrant is the statement that lets grantee open the databases on
// names.
func mysqlTenantGrant(on, grantee string) string {
	return "GRANT ALL ON " + on + ".* TO " + grantee
}

// WarnTenantDatabaseGrant logs one warning on MySQL when the pool's user
// holds no grant that covers tenant database names. MySQL refuses such a user
// a USE of a tenant database with access denied even when the database does
// not exist, so requests for a tenant other than the default may fail. A
// grant on each tenant database by name also works, which this check does not
// read. The caller runs it only where tenancy is on.
//
// A global privilege that opens databases covers every database, so it
// counts. A schema grant counts when its pattern matches a sample tenant
// name, which the server's own LIKE decides with the wildcards a grant uses.
// With partial_revokes on, the server reads those wildcards literally, so no
// schema grant counts. Roles are not expanded, as in WarnAdminRights. A read
// that fails logs nothing.
func WarnTenantDatabaseGrant(ctx context.Context, pool DB, logger *slog.Logger) {
	if pool.Engine() != "mysql" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, adminRightsReadLimit)
	defer cancel()
	row, err := pool.QueryRow(ctx, `SELECT g.grantee, @@GLOBAL.partial_revokes,
		(SELECT COUNT(*) FROM information_schema.USER_PRIVILEGES
			WHERE GRANTEE = g.grantee AND PRIVILEGE_TYPE IN `+mysqlDatabaseAccess+`),
		(SELECT COUNT(*) FROM information_schema.SCHEMA_PRIVILEGES
			WHERE GRANTEE = g.grantee AND PRIVILEGE_TYPE IN `+mysqlDatabaseAccess+`
			AND 'tenant_x' LIKE TABLE_SCHEMA)
		FROM (SELECT `+mysqlGrantee+` AS grantee) g`)
	if err != nil {
		return
	}
	var grantee string
	var partialRevokes, global, schema int
	if err := row.Scan(&grantee, &partialRevokes, &global, &schema); err != nil || global > 0 {
		return
	}
	if partialRevokes == 1 {
		logger.Warn("the database user holds no global grant that opens databases, and partial_revokes reads a wildcard grant literally, so requests for a tenant other than the default may fail unless each tenant database is granted by name",
			"grant", mysqlTenantGrant("`tenant_<slug>`", grantee), "docs", DatabaseUserDocs)
		return
	}
	if schema > 0 {
		return
	}
	logger.Warn("the database user holds no grant on tenant databases, so requests for a tenant other than the default may fail until the grant is added, "+mysqlPatternHint,
		"grant", mysqlTenantGrant(mysqlTenantPattern, grantee), "docs", DatabaseUserDocs)
}
