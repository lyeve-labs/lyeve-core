// Package testdb provides testcontainers-backed database helpers for
// integration tests. Each helper returns a db.DB backed by a fresh database
// on a shared server. Each test gets its own database for isolation. Postgres
// uses TEMPLATE for instant DB creation, while MySQL and MSSQL create and
// migrate each one, a few ahead of the tests that take them.
//
// The server is a running container labeled com.lyeve.testdb.server=<dialect>
// when there is one, so many test binaries can use one server. With none, each
// test binary starts its own container, once. A test that changes or reads
// state the whole server holds takes its database from OwnServer, which never
// uses the labeled one.
//
// A helper skips its test when CI_DIALECT names another dialect, before any
// container starts or any database is prepared. A run limited to one dialect
// then starts that dialect's server alone, whether or not the caller asked
// ShouldTest first.
package testdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql" // mysql driver for sql.Open
	_ "github.com/golang-migrate/migrate/v4/database/mysql"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/database/sqlserver"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	_ "github.com/jackc/pgx/v5/stdlib"      // pgx driver for sql.Open
	mssql "github.com/microsoft/go-mssqldb" // sqlserver driver for sql.Open

	"github.com/testcontainers/testcontainers-go"
	tcmssql "github.com/testcontainers/testcontainers-go/modules/mssql"
	"github.com/testcontainers/testcontainers-go/modules/mysql"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdialect"
)

// migrationsRoot returns the absolute path to the module's migrations
// directory.
func migrationsRoot() string {
	_, f, _, _ := runtime.Caller(0)
	// internal/testdb/ -> internal/ -> module root
	return filepath.Join(filepath.Dir(f), "..", "..", "migrations")
}

// containerImage resolves the Docker image to use for a given dialect. If the
// CI_IMAGE_<DIALECT> environment variable is set it overrides the default,
// allowing the CI matrix to inject different versions without code changes.
func containerImage(dialect, defaultImage string) string {
	if img := os.Getenv(imageVariable(dialect)); img != "" {
		return img
	}
	return defaultImage
}

func imageVariable(dialect string) string {
	return "CI_IMAGE_" + strings.ToUpper(dialect)
}

// ShouldTest returns true when the current runner should execute tests for the
// given adapter. In CI, CI_DIALECT gates each matrix job to a single dialect.
// Locally (CI_DIALECT unset), all dialects are enabled.
func ShouldTest(adapter string) bool {
	return testdialect.Enabled(adapter)
}

// Open is Postgres, MySQL or MSSQL by name, for a benchmark: the openers
// above take a *testing.T, and a benchmark holds a *testing.B.
func Open(tb testing.TB, dialect string) db.DB {
	tb.Helper()
	var d db.DB
	switch dialect {
	case "postgres":
		d, _ = postgresWithDSN(tb, DefaultMaxConns)
	case "mysql":
		d, _ = mysqlWithDSN(tb, DefaultMaxConns)
	case "mssql":
		d, _ = mssqlWithDSN(tb, DefaultMaxConns)
	default:
		tb.Fatalf("unknown dialect %q", dialect)
	}
	return d
}

// OwnServer is Open on the container this test binary started itself, with
// the database's DSN, for a test that changes or reads state the whole server
// holds: a global setting, an account with a fixed name, a count of every
// session. On a server other runs share, such a test breaks them or reads
// their work.
func OwnServer(t testing.TB, dialect string) (db.DB, string) {
	t.Helper()
	switch dialect {
	case "postgres":
		return postgresOn(t, pg.owned(t), DefaultMaxConns)
	case "mysql":
		return mysqlOn(t, mysqlDB.owned(t), DefaultMaxConns)
	case "mssql":
		return mssqlOn(t, mssqlDB.owned(t), DefaultMaxConns)
	}
	t.Fatalf("unknown dialect %q", dialect)
	return nil, ""
}

// errNotCovered refuses a container of a dialect the run leaves out. The
// helpers skip their test first, so no test sees it.
var errNotCovered = errors.New("CI_DIALECT names another dialect")

var dbSeq atomic.Int64 // monotonic counter for unique DB names

// DefaultMaxConns is the pool size every test database gets unless the test
// asks for more.
//
// It is deliberately small. Every suite in a test run can share one server per
// dialect, so a large default multiplies across every package running at once
// and starves them: Postgres ships 100 connection slots and a handful of
// parallel suites would exhaust them.
//
// A test whose subject is concurrency has to ask, because the cap silently
// bounds it: a 20-caller burst against a 4-connection pool is four callers at a
// time and nineteen waiting, so a race that needs more than four simultaneous
// sessions cannot happen and the test passes without ever reproducing it. Use
// the WithMaxConns constructors for those.
const DefaultMaxConns = 4

// dbName returns a database name no other test and no other run uses. A sweep
// finds a run's databases by these names, so ownNames lists every prefix.
func (s *server) dbName(prefix string) string {
	return fmt.Sprintf("%s_%s_%d", prefix, s.run, dbSeq.Add(1))
}

// Tenant returns a slug no other test and no other run uses, for a test that
// gives a tenant a database of its own. The database's name carries the slug,
// so a sweep finds it when the run ends before the test drops it. A sweep
// looks for a prefix of lower-case letters and underscores.
func Tenant(prefix string) string {
	return fmt.Sprintf("%s_%s_%d", prefix, runID, dbSeq.Add(1))
}

// CreateDatabase creates a database beside the test's own on a MySQL or SQL
// Server, such as a tenant's. The test drops it.
func CreateDatabase(ctx context.Context, pool db.DB, name string) error {
	if pool.Engine() == "mssql" {
		return createMSSQLDatabase(ctx, pool.SQLDB(), name)
	}
	_, err := pool.Exec(ctx, "CREATE DATABASE `"+name+"`")
	return err
}

// Postgres

var pg = newPostgres(serverLabel, runID)

func newPostgres(label, run string) *harness {
	return &harness{
		dialect:   "postgres",
		driver:    "pgx",
		port:      "5432",
		label:     label,
		run:       run,
		wait:      postgresStartupWait,
		user:      "POSTGRES_USER",
		admin:     "postgres",
		passwords: []string{"POSTGRES_PASSWORD"},
		start:     startPostgres,
		// The maintenance database, because nobody may be connected to a
		// template while it is cloned.
		adminDSN: func(a serverAddr) string { return pgDSN(a, "postgres") },
		named: func(dsn, name string) string {
			return dsn + "&application_name=" + url.QueryEscape(name)
		},
		locks: lockSQL{
			take: "SELECT CASE WHEN pg_try_advisory_lock(hashtextextended($1, 0)) THEN 1 ELSE 0 END",
			databases: `SELECT datname, CASE WHEN EXISTS (SELECT 1 FROM pg_stat_activity a
				WHERE a.datname = d.datname AND a.backend_type = 'client backend') THEN 1 ELSE 0 END FROM pg_database d`,
		},
		drop:  dropPostgres,
		setup: buildTemplate,
	}
}

// postgresStartupWait bounds how long a PostgreSQL server may take to accept
// connections.
const postgresStartupWait = 60 * time.Second

// postgresContainerOptions are the options the shared PostgreSQL container
// starts with.
func postgresContainerOptions() []testcontainers.ContainerCustomizer {
	return []testcontainers.ContainerCustomizer{
		postgres.WithDatabase("lyeve_test"),
		postgres.WithUsername("lyeve"),
		postgres.WithPassword("secret"),
		// Each test database is a copy of the template that is dropped when
		// its test ends, so the data directory lives in memory and the copies
		// never reach the disk. Each mount covers the volume one image line
		// declares, /var/lib/postgresql/data up to 17 and /var/lib/postgresql
		// from 18, because a declared volume no mount covers is created on
		// disk. PGDATA names the data directory, because the 18 image refuses
		// a mount at the old path while its data directory is left at the
		// default.
		testcontainers.WithTmpfs(map[string]string{
			"/var/lib/postgresql":      "rw",
			"/var/lib/postgresql/data": "rw",
		}),
		testcontainers.WithEnv(map[string]string{"PGDATA": "/var/lib/postgresql/data"}),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(postgresStartupWait),
		),
	}
}

func startPostgres(ctx context.Context) (testcontainers.Container, error) {
	if !testdialect.Enabled("postgres") {
		return nil, errNotCovered
	}
	return postgres.Run(ctx, containerImage("postgres", "postgres:16-alpine"),
		append(postgresContainerOptions(), testcontainers.WithName(ownContainerName("postgres")))...)
}

// buildTemplate creates the database every test database is cloned from, with
// the migrations and the registered DDL applied.
func buildTemplate(ctx context.Context, s *server) error {
	s.tplName = "pgtpl_" + s.run
	admin, err := sql.Open("pgx", pgDSN(s.serverAddr, "postgres"))
	if err != nil {
		return err
	}
	defer admin.Close()
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+s.tplName); err != nil {
		return fmt.Errorf("create template db: %w", err)
	}
	dsn := pgDSN(s.serverAddr, s.tplName)
	if _, err := db.Migrate(dsn, migrationsRoot(), nil); err != nil {
		return fmt.Errorf("migrate template db: %w", err)
	}
	// The tables suites registered, applied once here so every clone carries
	// them.
	s.ddlApplied, err = applyRegisteredDDLAt("pgx", dsn, "postgres")
	return err
}

// pgNewDB creates a fresh Postgres database on s. It uses CREATE DATABASE ...
// TEMPLATE for near-instant creation, with the migrations already applied.
// Returns the database name.
func pgNewDB(t testing.TB, s *server) string {
	t.Helper()
	if err := s.alive(context.Background()); err != nil {
		t.Fatal(err)
	}
	dbName := s.dbName("pgtest")

	admin, err := sql.Open("pgx", pgDSN(s.serverAddr, "postgres"))
	if err != nil {
		t.Fatalf("pg admin open: %v", err)
	}
	defer admin.Close()
	if _, err := admin.ExecContext(context.Background(),
		fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", dbName, s.tplName)); err != nil {
		t.Fatalf("CREATE DATABASE %s: %v", dbName, err)
	}
	dropAfter(t, pg, s, dbName)
	return dbName
}

// dropAfter drops a test's database when the test ends.
func dropAfter(t testing.TB, h *harness, s *server, dbName string) {
	t.Helper()
	t.Cleanup(func() {
		admin, err := sql.Open(h.driver, h.adminDSN(s.serverAddr))
		if err != nil {
			return
		}
		defer admin.Close()
		_ = h.drop(context.Background(), admin, dbName) // err suppressed: best-effort test cleanup
	})
}

func dropPostgres(ctx context.Context, c execer, name string) error {
	if _, err := c.ExecContext(ctx,
		`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1`, name); err != nil {
		return err
	}
	_, err := c.ExecContext(ctx, "DROP DATABASE IF EXISTS "+name)
	return err
}

// pgDSN is the administrator's DSN for one database.
func pgDSN(a serverAddr, dbName string) string {
	u := url.URL{
		Scheme: "postgres", User: url.UserPassword(a.user, a.password),
		Host: a.hostPort(), Path: "/" + dbName, RawQuery: "sslmode=disable",
	}
	return u.String()
}

// Postgres creates a fresh database from a pre-migrated template on the shared
// server and returns a db.DB connected to it. The database and connection are
// cleaned up when the test finishes.
func Postgres(t *testing.T) db.DB {
	t.Helper()
	return PostgresWithMaxConns(t, DefaultMaxConns)
}

// PostgresWithMaxConns is Postgres with the pool sized by the caller. Use it
// when the test is about concurrency: DefaultMaxConns bounds how many callers
// can be in the database at once, which silently caps what a burst test
// reproduces.
func PostgresWithMaxConns(t *testing.T, maxConns int) db.DB {
	t.Helper()
	d, _ := postgresWithDSN(t, maxConns)
	return d
}

// PostgresWithDSN is Postgres that also returns the database's DSN, for a
// test that opens a second pool on the same database the way the engine
// opens its side pools.
func PostgresWithDSN(t *testing.T) (db.DB, string) {
	t.Helper()
	return postgresWithDSN(t, DefaultMaxConns)
}

func postgresWithDSN(t testing.TB, maxConns int) (db.DB, string) {
	t.Helper()
	return postgresOn(t, pg.shared(t), maxConns)
}

func postgresOn(t testing.TB, s *server, maxConns int) (db.DB, string) {
	t.Helper()
	if maxConns < 1 {
		maxConns = DefaultMaxConns
	}
	dbName := pgNewDB(t, s) // TEMPLATE: migrations already applied
	dsn := pgDSN(s.serverAddr, dbName)
	d, err := db.Connect(context.Background(), dsn, int32(maxConns))
	if err != nil {
		t.Fatalf("connect to %s: %v", dbName, err)
	}
	t.Cleanup(func() { d.Close() })

	// The template carries what was registered before it was built. Anything
	// registered since goes on this database alone.
	if _, err := applyRegisteredDDL(context.Background(), d.SQLDB(), "postgres", s.ddlApplied); err != nil {
		t.Fatal(err)
	}

	return d, dsn
}

// MySQL

var mysqlDB = newMySQL(serverLabel, runID)

func newMySQL(label, run string) *harness {
	return &harness{
		dialect:   "mysql",
		driver:    "mysql",
		port:      "3306",
		label:     label,
		run:       run,
		wait:      mysqlStartupWait,
		admin:     "root",
		passwords: []string{"MYSQL_ROOT_PASSWORD"},
		start:     startMySQL,
		adminDSN:  func(a serverAddr) string { return mysqlDSN(a, "") },
		named: func(dsn, name string) string {
			return dsn + "&connectionAttributes=" + url.QueryEscape("program_name:"+name)
		},
		locks: lockSQL{
			take: "SELECT GET_LOCK(?, 0)",
			databases: `SELECT schema_name, EXISTS (SELECT 1 FROM performance_schema.threads
				WHERE processlist_db = schema_name) FROM information_schema.schemata`,
		},
		drop: dropMySQL,
	}
}

// mysqlStartupWait bounds how long the shared MySQL container may take to
// initialize its data directory and start listening.
const mysqlStartupWait = 90 * time.Second

// mysqlContainerOptions are the options the shared MySQL container starts
// with. The wait names its deadline, because a combined wait without one
// stops after a minute, whatever timeout its condition carries.
func mysqlContainerOptions() []testcontainers.ContainerCustomizer {
	return []testcontainers.ContainerCustomizer{
		mysql.WithDatabase("lyeve_test"),
		mysql.WithUsername("lyeve"),
		mysql.WithPassword("secret"),
		// Use utf8mb4_unicode_ci, the collation plugin migrations name.
		// Those plugins join against sys_ tables created by the server
		// default, and a stock mysql:8 defaults to utf8mb4_0900_ai_ci, so
		// the joins would fail in the harness with "illegal mix of
		// collations". That would be coverage lost to the harness rather
		// than a product fault.
		//
		// Every test creates a database and runs every migration in it,
		// and InnoDB writes each DDL statement to disk before it returns,
		// so the suite waited on fsync rather than on MySQL. The data
		// directory lives in memory and the server skips the flushes and
		// the binary log. A test database is thrown away when its test
		// ends, so nothing that durability protects is lost.
		testcontainers.WithCmd(
			"--character-set-server=utf8mb4",
			"--collation-server=utf8mb4_unicode_ci",
			"--innodb-flush-log-at-trx-commit=0",
			"--innodb-doublewrite=OFF",
			"--sync-binlog=0",
			"--skip-log-bin",
		),
		testcontainers.WithTmpfs(map[string]string{"/var/lib/mysql": "rw"}),
		testcontainers.WithWaitStrategyAndDeadline(mysqlStartupWait,
			wait.ForLog("port: 3306  MySQL Community Server").
				WithStartupTimeout(mysqlStartupWait),
		),
	}
}

func startMySQL(ctx context.Context) (testcontainers.Container, error) {
	if !testdialect.Enabled("mysql") {
		return nil, errNotCovered
	}
	return mysql.Run(ctx, containerImage("mysql", "mysql:8"),
		append(mysqlContainerOptions(), testcontainers.WithName(ownContainerName("mysql")))...)
}

func dropMySQL(ctx context.Context, c execer, name string) error {
	_, err := c.ExecContext(ctx, "DROP DATABASE IF EXISTS "+name)
	return err
}

// mysqlDSN is the administrator's go-sql-driver/mysql DSN for one database
// (empty string = no database).
func mysqlDSN(a serverAddr, dbName string) string {
	// No sql_mode override: the harness has to be the server an operator runs.
	//
	// ANSI_QUOTES, for one, makes MySQL read " as an identifier quote the way
	// PostgreSQL does, so a store that quoted its columns the PostgreSQL way
	// would look correct here and be rejected by a stock server with error
	// 1064. A stock MySQL 8 also sets NO_ZERO_DATE and ONLY_FULL_GROUP_BY,
	// which reject statements a relaxed mode would accept.
	// clientFoundRows matches what driverDSN sets on the engine's own MySQL
	// connection. Without it the harness counts changed rows while production
	// counts matched ones, so an idempotent update looks like a missing row
	// here and not there, or the reverse, which is the same class of mistake
	// as the sql_mode note above.
	return fmt.Sprintf("%s:%s@tcp(%s)/%s?parseTime=true&multiStatements=true&clientFoundRows=true",
		a.user, a.password, a.hostPort(), dbName)
}

// mysqlURL is the administrator's DSN for one database as an operator writes
// it: the mysql:// scheme and no driver parameters.
func mysqlURL(a serverAddr, dbName string) string {
	return fmt.Sprintf("mysql://%s@tcp(%s)/%s", url.UserPassword(a.user, a.password), a.hostPort(), dbName)
}

// MySQL creates a fresh database on the shared server, runs core migrations,
// and returns a db.DB.
func MySQL(t *testing.T) db.DB {
	t.Helper()
	return MySQLWithMaxConns(t, DefaultMaxConns)
}

// MySQLWithMaxConns is MySQL with the pool sized by the caller. See
// PostgresWithMaxConns for when to reach for it.
func MySQLWithMaxConns(t *testing.T, maxConns int) db.DB {
	t.Helper()
	d, _ := mysqlWithDSN(t, maxConns)
	return d
}

// MySQLWithDSN is MySQL that also returns the database's DSN. See
// PostgresWithDSN.
func MySQLWithDSN(t *testing.T) (db.DB, string) {
	t.Helper()
	return mysqlWithDSN(t, DefaultMaxConns)
}

func mysqlWithDSN(t testing.TB, maxConns int) (db.DB, string) {
	t.Helper()
	return mysqlOn(t, mysqlDB.shared(t), maxConns)
}

func mysqlOn(t testing.TB, s *server, maxConns int) (db.DB, string) {
	t.Helper()
	if maxConns < 1 {
		maxConns = DefaultMaxConns
	}
	ctx := context.Background()
	r := s.ready.take(func() readyDB { return prepareMySQL(s) })
	dbName := r.name
	if dbName != "" {
		dropAfter(t, mysqlDB, s, dbName)
	}
	if r.err != nil {
		t.Fatal(r.err)
	}

	dsn := mysqlDSN(s.serverAddr, dbName)
	d, err := db.Connect(ctx, dsn, int32(maxConns))
	if err != nil {
		t.Fatalf("connect to mysql %s: %v", dbName, err)
	}
	t.Cleanup(func() { d.Close() })
	t.Logf("mysql %s: applied %d migrations", dbName, r.migrations)

	// Anything registered after the database was prepared goes on it now.
	if _, err := applyRegisteredDDL(ctx, d.SQLDB(), "mysql", r.ddl); err != nil {
		t.Fatal(err)
	}

	return d, dsn
}

// prepareMySQL creates a test database on s, runs core migrations and the
// registered DDL in it, and returns it for a test to take.
func prepareMySQL(s *server) readyDB {
	if err := s.alive(context.Background()); err != nil {
		return readyDB{err: err}
	}
	dbName := s.dbName("mysqltest")
	adminDB, err := sql.Open("mysql", mysqlDSN(s.serverAddr, ""))
	if err != nil {
		return readyDB{err: fmt.Errorf("mysql admin open: %w", err)}
	}
	defer adminDB.Close()
	if _, err := adminDB.ExecContext(context.Background(), "CREATE DATABASE "+dbName); err != nil {
		return readyDB{err: fmt.Errorf("mysql CREATE DATABASE %s: %w", dbName, err)}
	}
	n, err := db.Migrate(mysqlURL(s.serverAddr, dbName)+"?multiStatements=true", migrationsRoot(), nil)
	if err != nil {
		return readyDB{name: dbName, err: fmt.Errorf("migrate mysql %s: %w", dbName, err)}
	}
	ddl, err := applyRegisteredDDLAt("mysql", mysqlDSN(s.serverAddr, dbName), "mysql")
	if err != nil {
		return readyDB{name: dbName, err: err}
	}
	return readyDB{name: dbName, migrations: n, ddl: ddl}
}

// MySQLStockDatabase creates an empty database on the shared MySQL server and
// returns its URL the way an operator writes one: the mysql:// scheme and no
// driver parameters. Nothing is migrated.
//
// The database takes utf8mb4_0900_ai_ci, the default a stock MySQL 8 server
// and its official image give a CREATE DATABASE that names no collation. The
// harness server runs utf8mb4_unicode_ci so that every other test can migrate,
// which also hides the database an operator actually starts from.
func MySQLStockDatabase(t *testing.T) string {
	t.Helper()
	s := mysqlDB.shared(t)
	ctx := context.Background()
	if err := s.alive(ctx); err != nil {
		t.Fatal(err)
	}
	dbName := s.dbName("mysqlstock")

	adminDB, err := sql.Open("mysql", mysqlDSN(s.serverAddr, ""))
	if err != nil {
		t.Fatalf("mysql admin open: %v", err)
	}
	defer adminDB.Close()
	if _, err := adminDB.ExecContext(ctx,
		"CREATE DATABASE "+dbName+" CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci"); err != nil {
		t.Fatalf("mysql CREATE DATABASE %s: %v", dbName, err)
	}
	dropAfter(t, mysqlDB, s, dbName)
	return mysqlURL(s.serverAddr, dbName)
}

// MSSQL

var mssqlDB = newMSSQL(serverLabel, runID)

func newMSSQL(label, run string) *harness {
	return &harness{
		dialect:   "mssql",
		driver:    "sqlserver",
		port:      "1433",
		label:     label,
		run:       run,
		wait:      mssqlStartupWait,
		admin:     "sa",
		passwords: []string{"MSSQL_SA_PASSWORD", "SA_PASSWORD"},
		start:     startMSSQL,
		adminDSN:  mssqlAdminDSN,
		named: func(dsn, name string) string {
			return dsn + "&app+name=" + url.QueryEscape(name)
		},
		locks: lockSQL{
			take: `DECLARE @got int;
				EXEC @got = sp_getapplock @Resource = @p1, @LockMode = 'Exclusive', @LockOwner = 'Session', @LockTimeout = 0;
				SELECT CASE WHEN @got >= 0 THEN 1 ELSE 0 END`,
			databases: `SELECT name, CASE WHEN EXISTS (SELECT 1 FROM sys.dm_exec_sessions s
				WHERE s.database_id = d.database_id AND s.is_user_process = 1) THEN 1 ELSE 0 END FROM sys.databases d`,
		},
		drop: dropMSSQL,
	}
}

// mssqlStartupWait bounds how long the shared SQL Server container may take
// to finish recovery. azure-sql-edge needs more than a minute on a loaded
// host, and the module's own wait gave it one minute, which failed every
// SQL Server test of a run at once.
const mssqlStartupWait = 4 * time.Minute

// mssqlContainerOptions are the options the shared SQL Server container
// starts with. The wait replaces the module's, with the same two conditions,
// and each one carries the longer timeout because a condition with none
// falls back to a minute of its own.
func mssqlContainerOptions() []testcontainers.ContainerCustomizer {
	return []testcontainers.ContainerCustomizer{
		tcmssql.WithAcceptEULA(),
		tcmssql.WithPassword("Str0ng@Passw0rd"),
		// Every test database is created and dropped within its test, so the
		// data directory lives in memory. SQL Server opens its files with
		// O_DIRECT, which tmpfs accepts.
		testcontainers.WithTmpfs(map[string]string{"/var/opt/mssql": "rw"}),
		testcontainers.WithWaitStrategyAndDeadline(mssqlStartupWait,
			wait.ForListeningPort("1433/tcp").WithStartupTimeout(mssqlStartupWait),
			wait.ForLog("Recovery is complete.").WithStartupTimeout(mssqlStartupWait),
		),
	}
}

func startMSSQL(ctx context.Context) (testcontainers.Container, error) {
	if !testdialect.Enabled("mssql") {
		return nil, errNotCovered
	}
	return tcmssql.Run(ctx, containerImage("mssql", testdialect.MSSQLImage),
		append(mssqlContainerOptions(), testcontainers.WithName(ownContainerName("mssql")))...)
}

// dropMSSQL ends the sessions in a database and drops it. It drops nothing
// when another run's sweep was first.
func dropMSSQL(ctx context.Context, c execer, name string) error {
	_, err := c.ExecContext(ctx, fmt.Sprintf(`IF DB_ID('%[1]s') IS NOT NULL
		BEGIN
			ALTER DATABASE [%[1]s] SET SINGLE_USER WITH ROLLBACK IMMEDIATE;
			DROP DATABASE [%[1]s];
		END`, name))
	return err
}

// mssqlAdminDSN is the administrator's DSN with no database named, which
// connects to master.
func mssqlAdminDSN(a serverAddr) string {
	u := url.URL{
		Scheme: "sqlserver", User: url.UserPassword(a.user, a.password),
		Host: a.hostPort(), RawQuery: "encrypt=disable&TrustServerCertificate=true",
	}
	return u.String()
}

// mssqlDSN is the administrator's DSN for one database.
func mssqlDSN(a serverAddr, dbName string) string {
	return mssqlAdminDSN(a) + "&database=" + dbName
}

// MSSQL creates a fresh database on the shared server, runs core migrations,
// and returns a db.DB.
func MSSQL(t *testing.T) db.DB {
	t.Helper()
	return MSSQLWithMaxConns(t, DefaultMaxConns)
}

// MSSQLWithMaxConns is MSSQL with the pool sized by the caller. See
// PostgresWithMaxConns for when to reach for it.
func MSSQLWithMaxConns(t *testing.T, maxConns int) db.DB {
	t.Helper()
	d, _ := mssqlWithDSN(t, maxConns)
	return d
}

// MSSQLWithDSN is MSSQL that also returns the database's DSN. See
// PostgresWithDSN.
func MSSQLWithDSN(t *testing.T) (db.DB, string) {
	t.Helper()
	return mssqlWithDSN(t, DefaultMaxConns)
}

func mssqlWithDSN(t testing.TB, maxConns int) (db.DB, string) {
	t.Helper()
	return mssqlOn(t, mssqlDB.shared(t), maxConns)
}

func mssqlOn(t testing.TB, s *server, maxConns int) (db.DB, string) {
	t.Helper()
	if maxConns < 1 {
		maxConns = DefaultMaxConns
	}
	ctx := context.Background()
	r := s.ready.take(func() readyDB { return prepareMSSQL(s) })
	dbName := r.name
	if dbName != "" {
		dropAfter(t, mssqlDB, s, dbName)
	}
	if r.err != nil {
		t.Fatal(r.err)
	}

	testDSN := mssqlDSN(s.serverAddr, dbName)
	d, err := db.Connect(ctx, testDSN, int32(maxConns))
	if err != nil {
		t.Fatalf("connect to mssql %s: %v", dbName, err)
	}
	t.Cleanup(func() { d.Close() })
	t.Logf("mssql %s: applied %d migrations", dbName, r.migrations)

	// Anything registered after the database was prepared goes on it now.
	if _, err := applyRegisteredDDL(ctx, d.SQLDB(), "mssql", r.ddl); err != nil {
		t.Fatal(err)
	}

	return d, testDSN
}

// prepareMSSQL creates a test database on s, runs core migrations and the
// registered DDL in it, and returns it for a test to take.
func prepareMSSQL(s *server) readyDB {
	if err := s.alive(context.Background()); err != nil {
		return readyDB{err: err}
	}
	dbName := s.dbName("mssqltest")
	adminDB, err := sql.Open("sqlserver", mssqlAdminDSN(s.serverAddr))
	if err != nil {
		return readyDB{err: fmt.Errorf("mssql admin open: %w", err)}
	}
	defer adminDB.Close()
	if err := createMSSQLDatabase(context.Background(), adminDB, dbName); err != nil {
		return readyDB{err: fmt.Errorf("mssql CREATE DATABASE %s: %w", dbName, err)}
	}
	testDSN := mssqlDSN(s.serverAddr, dbName)
	n, err := db.Migrate(testDSN, migrationsRoot(), nil)
	if err != nil {
		return readyDB{name: dbName, err: fmt.Errorf("migrate mssql %s: %w", dbName, err)}
	}
	ddl, err := applyRegisteredDDLAt("sqlserver", testDSN, "mssql")
	if err != nil {
		return readyDB{name: dbName, err: err}
	}
	return readyDB{name: dbName, migrations: n, ddl: ddl}
}

// mssqlModelLocked is SQL Server's refusal of a CREATE DATABASE while another
// statement holds the model database, which every new database is copied
// from. Two preparations run at once and a finished test drops its database
// beside them, so a create can meet another statement's lock, and the server
// asks for the statement to be retried.
const mssqlModelLocked = 1807

// mssqlCreateWait bounds how long a CREATE DATABASE keeps retrying the model
// lock. Each attempt also waits about 20 seconds on the server before it is
// refused, so a create can take up to about 80 seconds in all.
const mssqlCreateWait = time.Minute

// createMSSQLDatabase creates dbName, retrying while another statement holds
// the model database.
func createMSSQLDatabase(ctx context.Context, admin *sql.DB, dbName string) error {
	stmt := fmt.Sprintf("CREATE DATABASE [%s]", dbName)
	deadline := time.Now().Add(mssqlCreateWait)
	for {
		_, err := admin.ExecContext(ctx, stmt)
		if err == nil || !mssqlModelIsLocked(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// mssqlModelIsLocked reports whether err carries error 1807. The driver
// numbers an error after the last message of its batch, and SQL Server
// follows 1807 with 1802, so every message of the batch is read.
func mssqlModelIsLocked(err error) bool {
	var msErr mssql.Error
	if !errors.As(err, &msErr) {
		return false
	}
	for _, e := range append([]mssql.Error{msErr}, msErr.All...) {
		if e.Number == mssqlModelLocked {
			return true
		}
	}
	return false
}
