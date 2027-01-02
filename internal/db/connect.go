package db

import (
	"context"
	"crypto/md5" //nolint:gosec // MD5 names a lock
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/golang-migrate/migrate/v4"
	_ "github.com/jackc/pgx/v5/stdlib" // PostgreSQL driver registration
	"github.com/lyeve-labs/lyeve-core/internal/db/dialect"
	mssql "github.com/microsoft/go-mssqldb"
)

// Connect opens a database connection pool to the given DSN with optional
// maxConns limit. It infers the engine from the DSN scheme, applies a
// 1-hour connection lifetime, and pings to fail fast on a bad DSN.
func Connect(ctx context.Context, dsn string, maxConns int32) (DB, error) {
	return ConnectWithOptions(ctx, dsn, ConnectOptions{
		MaxConns:        maxConns,
		MinConns:        2,
		ConnMaxLifetime: 1 * time.Hour,
		ConnMaxIdleTime: 5 * time.Minute,
	})
}

// ConnectWithOptions opens the database via pgx/v5/stdlib (driver name "pgx"),
// applies pool tuning, pings to fail fast on a bad DSN, and returns the DB
// interface. The engine is inferred from the DSN scheme and drives the
// dialect-aware placeholder rewrite inside the impl.
func ConnectWithOptions(ctx context.Context, dsn string, opts ConnectOptions) (DB, error) {
	engine := EngineFromDSN(dsn)
	d, err := dialect.New(engine)
	if err != nil {
		return nil, fmt.Errorf("dialect for %s: %w", engine, err)
	}

	if opts.StatementTimeout <= 0 {
		opts.StatementTimeout = 30 * time.Second
	}
	// Prevents indefinite hangs when the database is unreachable.
	if opts.ConnectTimeout <= 0 {
		opts.ConnectTimeout = 10 * time.Second
	}
	dsn = applyConnectTimeout(dsn, engine, opts.ConnectTimeout)

	dsn = applyStatementTimeout(dsn, engine, opts.StatementTimeout)

	// MSSQL takes its lock limit from the connector, PG and MySQL from the
	// DSN.
	var db *sql.DB
	switch engine {
	case "mssql":
		connector, err := mssqlConnector(dsn, opts.StatementTimeout)
		if err != nil {
			return nil, fmt.Errorf("mssql connector: %w", err)
		}
		db = sql.OpenDB(mssqlCancelConnector{connector})
	case "mysql":
		connector, err := connectorForDSN(engine, driverDSN(engine, dsn))
		if err != nil {
			return nil, fmt.Errorf("open database: %w", err)
		}
		db = sql.OpenDB(connector)
	default:
		db, err = sql.Open(driverNameFor(engine), driverDSN(engine, dsn))
		if err != nil {
			return nil, fmt.Errorf("open database: %w", err)
		}
	}
	if opts.MaxConns > 0 {
		db.SetMaxOpenConns(int(opts.MaxConns))
		// Keep the idle pool the same size as the open pool. Setting
		// MaxIdleConns below MaxOpenConns makes database/sql close and
		// reopen connections on every load burst (churn), which under
		// parallel load shows up as pool-health warnings and 503s.
		db.SetMaxIdleConns(int(opts.MaxConns))
	}
	// Connection lifetime: prevents connection-stickiness to decommissioned
	// backend servers and reduces memory fragmentation from long-lived TCP sessions.
	if opts.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(opts.ConnMaxLifetime)
	} else {
		db.SetConnMaxLifetime(1 * time.Hour) // safe default
	}
	// Idle connection timeout: reaps idle connections, freeing backend slots.
	if opts.ConnMaxIdleTime > 0 {
		db.SetConnMaxIdleTime(opts.ConnMaxIdleTime)
	} else {
		db.SetConnMaxIdleTime(5 * time.Minute) // safe default
	}
	// An explicit HealthCheckPeriod sets ConnMaxIdleTime.
	if opts.HealthCheckPeriod > 0 {
		db.SetConnMaxIdleTime(opts.HealthCheckPeriod)
	}

	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	warnIfPoolCrowdsServer(ctx, db, engine, opts.MaxConns)

	return &sqlDB{db: db, dialect: d, dbName: currentDatabase(ctx, db, engine)}, nil
}

// currentDatabase asks the server which database the DSN landed on, for the
// engines whose tenancy strategy has to be able to put a connection back on it.
//
// Asked rather than parsed out of the DSN because there are three DSN grammars
// and the answer has to be exactly the name the server will accept in a USE.
// One query at boot. The result never changes for the life of the pool.
//
// A server that will not answer is not a reason to refuse to start: the tenancy
// strategy degrades to leaving the connection where it found it.
func currentDatabase(ctx context.Context, db *sql.DB, engine string) string {
	var q string
	switch engine {
	case "mysql":
		q = "SELECT DATABASE()"
	case "mssql":
		q = "SELECT DB_NAME()"
	default:
		return ""
	}
	var name sql.NullString
	if err := db.QueryRowContext(ctx, q).Scan(&name); err != nil {
		slog.WarnContext(ctx, "could not read the engine's own database name; tenant connections will not be re-pinned to it",
			"engine", engine, "error", err)
		return ""
	}
	return name.String
}

// poolCrowdingRatio is the share of the server's connection limit a single
// instance may claim before the pool is worth a warning. A third leaves room
// for two more instances plus the operator's own psql session.
const poolCrowdingRatio = 0.34

// warnIfPoolCrowdsServer logs when this instance's pool is a large fraction of
// what the server will accept.
//
// Exhausting the limit does not fail here, it fails on whichever instance
// connects next, with "sorry, too many clients already" and no indication that
// another instance took the slots. Reading the server's own setting turns
// that into one line at boot on the instance responsible.
//
// Advisory only: an operator who has sized the database for it should not be
// blocked from running a wide pool, and a server that will not answer the
// question is not a reason to refuse to start.
func warnIfPoolCrowdsServer(ctx context.Context, db *sql.DB, engine string, maxConns int32) {
	serverMax, crowded := poolCrowding(ctx, db, engine, maxConns)
	if !crowded {
		return
	}
	slog.Warn("database connection pool claims a large share of the server limit",
		"engine", engine,
		"pool_max_conns", maxConns,
		"server_max_connections", serverMax,
		"instances_that_fit", serverMax/int(maxConns),
		"hint", "lower DATABASE_MAX_CONNECTIONS or raise the server limit before scaling out")
}

// PoolCrowdingWarning runs the boot's crowding check for a pool resized while
// the engine runs, and returns the warning to show, or "" when the pool is
// not crowded or the server does not say its limit.
func PoolCrowdingWarning(ctx context.Context, db *sql.DB, engine string, maxConns int32) string {
	serverMax, crowded := poolCrowding(ctx, db, engine, maxConns)
	if !crowded {
		return ""
	}
	return fmt.Sprintf("a pool of %d connections claims more than a third of the %d the database accepts, so %d replicas fill it",
		maxConns, serverMax, serverMax/int(maxConns))
}

// poolCrowding reads the server's connection limit and reports whether a
// pool of maxConns crowds it.
func poolCrowding(ctx context.Context, db *sql.DB, engine string, maxConns int32) (serverMax int, crowded bool) {
	if maxConns <= 0 {
		return 0, false
	}
	serverMax, err := ServerConnLimit(ctx, db, engine)
	if err != nil {
		return 0, false
	}
	return serverMax, poolCrowdsServer(maxConns, serverMax)
}

// ErrNoFixedConnLimit is the answer of a server that sets no fixed connection
// limit and accepts connections on demand.
var ErrNoFixedConnLimit = errors.New("the database sets no fixed connection limit")

// errNoConnLimitRead is the answer for an engine with no limit to read.
var errNoConnLimitRead = errors.New("the database has no connection limit to read")

// ServerConnLimit returns the number of connections the server accepts from
// ordinary accounts, or ErrNoFixedConnLimit when it sets none.
//
// PostgreSQL keeps some of max_connections for superusers and, from version
// 16, for roles granted pg_use_reserved_connections, so those are left out.
// SQL Server's @@MAX_CONNECTIONS is the most it could ever accept, 32767,
// whatever the user connections option says, so the option is read instead.
func ServerConnLimit(ctx context.Context, db *sql.DB, engine string) (int, error) {
	switch engine {
	case "postgres", "postgresql":
		return postgresConnLimit(ctx, db)
	case "mysql":
		// One more session stays open to an account holding
		// CONNECTION_ADMIN, which an ordinary pool cannot use.
		var n int
		if err := db.QueryRowContext(ctx, "SELECT @@max_connections").Scan(&n); err != nil {
			return 0, fmt.Errorf("read max_connections: %w", err)
		}
		return n, nil
	case "mssql":
		return mssqlConnLimit(ctx, db)
	default:
		return 0, errNoConnLimitRead
	}
}

// postgresConnLimit is max_connections less the reserved slots.
func postgresConnLimit(ctx context.Context, db *sql.DB) (int, error) {
	rows, err := db.QueryContext(ctx, `SELECT name, setting FROM pg_settings
		WHERE name IN ('max_connections', 'superuser_reserved_connections', 'reserved_connections')`)
	if err != nil {
		return 0, fmt.Errorf("read connection settings: %w", err)
	}
	defer rows.Close()
	limit := -1
	reserved := 0
	for rows.Next() {
		var name, setting string
		if err := rows.Scan(&name, &setting); err != nil {
			return 0, fmt.Errorf("scan connection setting: %w", err)
		}
		var n int
		if _, err := fmt.Sscan(setting, &n); err != nil {
			return 0, fmt.Errorf("parse %s: %w", name, err)
		}
		if name == "max_connections" {
			limit = n
		} else {
			reserved += n
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("read connection settings: %w", err)
	}
	if limit-reserved <= 0 {
		return 0, fmt.Errorf("max_connections %d leaves no slot past %d reserved", limit, reserved)
	}
	return limit - reserved, nil
}

// mssqlConnLimit reads the user connections option. Its default, 0, lets SQL
// Server open connections on demand up to its maximum, which is no fixed
// limit to size a pool against.
func mssqlConnLimit(ctx context.Context, db *sql.DB) (int, error) {
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT CAST(value_in_use AS INT) FROM sys.configurations WHERE name = 'user connections'`).Scan(&n); err != nil {
		return 0, fmt.Errorf("read user connections: %w", err)
	}
	switch {
	case n < 0:
		return 0, fmt.Errorf("user connections reads %d", n)
	case n == 0:
		return 0, ErrNoFixedConnLimit
	default:
		return n, nil
	}
}

// poolCrowdsServer reports whether a pool of maxConns claims a large enough
// share of a serverMax-connection server to be worth warning about. A server
// that does not report a usable limit is never crowded.
func poolCrowdsServer(maxConns int32, serverMax int) bool {
	if maxConns <= 0 || serverMax <= 0 {
		return false
	}
	return float64(maxConns) > float64(serverMax)*poolCrowdingRatio
}

// MigrationsTable is where the engine records the newest of its own
// migrations applied, one row as golang-migrate keeps it. It is named apart
// from golang-migrate's default and from each plugin's
// plugin_<name>_schema_migrations, so no other migrator reads or writes it.
const MigrationsTable = "engine_schema_migrations"

// VersionSeed reports the engine schema version a database already holds when
// MigrationsTable is empty, or false when it holds none. Migrate asks it once,
// before the table records anything, so a build can carry the version of an
// install that recorded it some other way. A seed that errors stops the boot,
// because guessing a schema version is how a migration runs twice.
type VersionSeed func(ctx context.Context, db *sql.DB, engine string) (uint, bool, error)

// Migrate applies pending up-migrations for whatever engine the dsn targets,
// reading from the matching subdirectory of migrationsRoot: postgres -> psql,
// mysql -> mysql, mssql -> mssql. The engine is detected from the connection
// string at boot, so one MIGRATIONS_PATH covers every engine without extra
// config. Returns the number of migrations applied (0 = already current).
//
// An advisory lock is acquired before running migrations to prevent two
// instances from racing during concurrent startup.
func Migrate(dsn, migrationsRoot string, seed VersionSeed) (int, error) {
	engine := EngineFromDSN(dsn)
	abs, err := filepath.Abs(filepath.Join(migrationsRoot, engineDir(engine)))
	if err != nil {
		return 0, fmt.Errorf("resolve migrations path: %w", err)
	}

	// Acquire advisory lock to prevent dual-instance migration races.
	migrateDSN := dsn
	if !strings.Contains(dsn, "://") {
		migrateDSN = engine + ":" + "/" + "/" + dsn
	}
	lockDB, err := sql.Open(driverNameFor(engine), driverDSN(engine, migrateDSN))
	if err != nil {
		return 0, fmt.Errorf("open lock connection: %w", err)
	}
	defer lockDB.Close()

	lockConn, err := lockDB.Conn(context.Background())
	if err != nil {
		return 0, fmt.Errorf("acquire lock connection: %w", err)
	}
	defer lockConn.Close()

	if err := waitForMigrationLock(context.Background(), lockConn, engine); err != nil {
		return 0, err
	}
	// Lock auto-releases when lockConn is closed on function return.

	if engine == "mysql" {
		if err := ensureMySQLCollation(context.Background(), lockConn); err != nil {
			return 0, err
		}
	}

	// golang-migrate opens a session of its own, so on MySQL it gets the
	// settings every engine pool carries (UTC, changed-row counts), with the
	// scheme put back that its driver reads.
	migratorURL := migrateDSN
	if engine == "mysql" {
		migratorURL = "mysql://" + driverDSN(engine, migrateDSN)
	}
	m, err := migrate.New("file://"+abs, withMigrationsTable(migratorURL))
	if err != nil {
		return 0, fmt.Errorf("create migrator (%s): %w", engine, err)
	}
	defer m.Close()

	if seed != nil {
		if _, _, verr := m.Version(); errors.Is(verr, migrate.ErrNilVersion) {
			v, ok, err := seed(context.Background(), lockDB, engine)
			if err != nil {
				return 0, fmt.Errorf("seed schema version: %w", err)
			}
			if ok {
				if err := m.Force(int(v)); err != nil {
					return 0, fmt.Errorf("record seeded schema version %d: %w", v, err)
				}
			}
		}
	}

	before, _, _ := m.Version()
	if err := rewriteAddressesBeforeBinaryKeys(context.Background(), m, engine, dsn, abs); err != nil {
		return 0, err
	}
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return 0, fmt.Errorf("run migrations: %w", err)
	}
	after, _, _ := m.Version()
	return int(after) - int(before), nil
}

// binaryAddressKeys is the migration that makes the account address keys
// compare by byte on MySQL and SQL Server.
const binaryAddressKeys = 12

// addressRewriteOptions connect the rewrite before binaryAddressKeys. Its
// scan reads every account, so on MySQL a statement gets 24 hours of run time
// instead of the pool's 30 seconds. SQL Server bounds no run time, and there
// the option bounds each lock wait to 24 hours.
var addressRewriteOptions = ConnectOptions{MaxConns: 2, StatementTimeout: 24 * time.Hour}

// rewriteAddressesBeforeBinaryKeys puts every account address in its one
// Unicode form before binaryAddressKeys runs. From that migration on, an exact
// lookup misses a row stored in another form, and the key admits a second
// account in the form the lookup uses. Under the folding keys before it no
// such second account can exist, so the rewrite has to finish first.
//
// It runs on MySQL and SQL Server under the migration lock, only while the
// database records a version below binaryAddressKeys: the schema is migrated
// to the version before it, every row is rewritten under
// addressRewriteOptions, and a failure stops the boot before the keys change.
// The migration changes nothing on PostgreSQL, whose rows the rewrite after
// the migrations covers. A fresh database holds no rows and goes on. A
// migrations directory without both versions, such as a test's own, skips it.
func rewriteAddressesBeforeBinaryKeys(ctx context.Context, m *migrate.Migrate, engine, dsn, dir string) error {
	if engine != "mysql" && engine != "mssql" {
		return nil
	}
	for _, v := range []int{binaryAddressKeys - 1, binaryAddressKeys} {
		if found, _ := filepath.Glob(filepath.Join(dir, fmt.Sprintf("%03d_*.up.sql", v))); len(found) == 0 {
			return nil
		}
	}
	v, dirty, err := m.Version()
	switch {
	case errors.Is(err, migrate.ErrNilVersion):
	case err != nil:
		return fmt.Errorf("read schema version: %w", err)
	case dirty || v >= binaryAddressKeys:
		return nil
	}
	if err := m.Migrate(binaryAddressKeys - 1); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("run migrations: %w", err)
	}
	pool, err := ConnectWithOptions(ctx, dsn, addressRewriteOptions)
	if err != nil {
		return fmt.Errorf("rewrite account addresses: connect: %w", err)
	}
	defer func() { _ = pool.Close() }()
	var report AccountEmailFormReport
	err = rewriteEveryAccountAddress(ctx, pool, &report)
	logAccountEmailForm(nil, report)
	if err != nil {
		return fmt.Errorf("rewrite account addresses before migration %d: %w", binaryAddressKeys, err)
	}
	return nil
}

// mysqlCollation is the collation every MySQL table the engine and its plugins
// create must share. Plugin migrations name it on their tables, and the
// engine's take the database default, so the two meet in joins and foreign
// keys only when the database default is this one too.
const mysqlCollation = "utf8mb4_unicode_ci"

// ensureMySQLCollation gives a database the engine has not yet installed into
// the collation its tables need.
//
// MySQL 8 and later default a new database to utf8mb4_0900_ai_ci, and so does
// the official container image. Under that default the engine's tables and a
// plugin's disagree, and the first migration that compares them fails with
// error 1267, "Illegal mix of collations". Changing a database's default
// alters no existing table, so it is safe while the engine's tables are absent.
// Once they exist under another collation it would split them further, so the
// engine only says what is wrong.
func ensureMySQLCollation(ctx context.Context, conn *sql.Conn) error {
	var collation string
	if err := conn.QueryRowContext(ctx, "SELECT @@collation_database").Scan(&collation); err != nil {
		return fmt.Errorf("read database collation: %w", err)
	}
	if collation == mysqlCollation {
		return nil
	}
	var installed int
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = 'sys_users'").Scan(&installed); err != nil {
		return fmt.Errorf("read installed tables: %w", err)
	}
	if installed > 0 {
		slog.Warn("database default collation differs from the engine's tables",
			"collation", collation, "want", mysqlCollation,
			"fix", "create the database with CHARACTER SET utf8mb4 COLLATE "+mysqlCollation)
		return nil
	}
	if _, err := conn.ExecContext(ctx, "ALTER DATABASE CHARACTER SET utf8mb4 COLLATE "+mysqlCollation); err != nil {
		return fmt.Errorf("set database collation to %s (create the database with CHARACTER SET utf8mb4 COLLATE %s): %w",
			mysqlCollation, mysqlCollation, err)
	}
	slog.Info("set the database default collation", "from", collation, "to", mysqlCollation)
	return nil
}

// withMigrationsTable points golang-migrate at MigrationsTable. Every driver
// the engine uses reads the table name from the same query parameter.
func withMigrationsTable(dsn string) string {
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + "x-migrations-table=" + MigrationsTable
}

// migrationLockWait bounds how long a starting instance waits for another
// instance to finish migrating. Long enough for a large migration on a cold
// database, short enough that a genuinely stuck lock surfaces as a boot failure
// rather than a hang.
const migrationLockWait = 3 * time.Minute

// migrationLockPoll is the gap between acquisition attempts. All three engines
// expose only a try-acquire that fits one statement, so the wait is a poll.
const migrationLockPoll = time.Second

// waitForMigrationLock blocks until the migration advisory lock is held, the
// context is done, or migrationLockWait elapses.
//
// It waits rather than failing on the first refusal because every replicated
// deployment starts its instances at once. A try-acquire treated as fatal would
// let the first instance migrate and abort boot on the rest, so a Deployment
// with replicas > 1 would crash-loop every pod but one on its first rollout.
// The waiters find nothing left to apply once the holder is done and continue
// normally.
func waitForMigrationLock(ctx context.Context, conn *sql.Conn, engine string) error {
	deadline := time.Now().Add(migrationLockWait)
	for attempt := 0; ; attempt++ {
		locked, err := tryMigrationLock(ctx, conn, engine)
		if err != nil {
			return fmt.Errorf("acquire advisory lock: %w", err)
		}
		if locked {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("migration lock held by another instance for longer than %s", migrationLockWait)
		}
		if attempt == 0 {
			slog.Info("migration lock held by another instance, waiting",
				"engine", engine, "timeout", migrationLockWait.String())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(migrationLockPoll):
		}
	}
}

// tryMigrationLock attempts a single non-blocking acquire on the engine's
// advisory lock, reporting whether it was granted.
func tryMigrationLock(ctx context.Context, conn *sql.Conn, engine string) (bool, error) {
	switch engine {
	case "postgres":
		var locked bool
		if err := conn.QueryRowContext(ctx,
			"SELECT pg_try_advisory_lock(hashtext('lyeve_migration'))").Scan(&locked); err != nil {
			return false, err
		}
		return locked, nil
	case "mysql":
		// GET_LOCK names are server-wide and capped at 64 characters, so the
		// lock is keyed by a digest of the target schema. Two instances
		// migrating different databases on one server must not block each other.
		name, err := mysqlSchemaLockName(ctx, conn, "lyeve_migration")
		if err != nil {
			return false, err
		}
		var result sql.NullInt64
		if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK('"+name+"', 0)").Scan(&result); err != nil {
			return false, err
		}
		return result.Valid && result.Int64 == 1, nil
	case "mssql":
		var code int
		if err := conn.QueryRowContext(ctx,
			"DECLARE @result INT; EXEC @result = sp_getapplock @Resource='lyeve_migration', @LockMode='Exclusive', @LockOwner='Session', @LockTimeout=0; SELECT @result").Scan(&code); err != nil {
			return false, err
		}
		return code >= 0, nil
	default:
		// No advisory lock for this engine: proceed rather than block forever.
		return true, nil
	}
}

// mysqlSchemaLockName returns prefix, an underscore and the MD5 of the current
// schema's name in lowercase hex: the name CONCAT(prefix, '_', MD5(DATABASE()))
// gave when the server computed it. The digest is taken here because MySQL 9
// has no MD5 function, and it stays MD5 so an engine that still asks the server
// for it takes the same lock during an upgrade. It is a lock key, not a
// security control, and hex after a fixed prefix is safe to inline in SQL.
func mysqlSchemaLockName(ctx context.Context, conn *sql.Conn, prefix string) (string, error) {
	var schema sql.NullString
	if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&schema); err != nil {
		return "", fmt.Errorf("read current schema: %w", err)
	}
	sum := md5.Sum([]byte(schema.String)) //nolint:gosec // a lock key, not a security control
	return prefix + "_" + hex.EncodeToString(sum[:]), nil
}

// EngineFromDSN identifies the database engine a connection string targets, from
// its URL scheme: postgres/postgresql, mysql, or sqlserver/mssql. For go-sql-
// driver/mysql (user:***@tcp(host:port)/dbname, no scheme prefix), the
// @tcp( marker is detected. Anything else (including keyword-form Postgres DSNs like
// "host=... dbname=...") falls back to postgres.
func EngineFromDSN(dsn string) string {
	scheme := dsn
	if i := strings.Index(scheme, "://"); i >= 0 {
		scheme = strings.ToLower(scheme[:i])
	}
	switch scheme {
	case "mysql":
		return "mysql"
	case "sqlserver", "mssql":
		return "mssql"
	default:
		// go-sql-driver/mysql DSN format: user:***@tcp(host:port)/dbname
		if strings.Contains(dsn, "@tcp(") {
			return "mysql"
		}
		return "postgres"
	}
}

// driverDSN converts a golang-migrate URL into the form its database/sql
// driver expects. go-sql-driver/mysql rejects the "mysql://" scheme: it
// reads everything before the first colon as the username, so a schemed DSN
// authenticates as "mysql" and fails. pgx and go-mssqldb both accept URLs
// unchanged.
func driverDSN(engine, dsn string) string {
	if engine == "mysql" {
		return withUTCLocation(withParseTime(withClientFoundRows(withMultiStatements(strings.TrimPrefix(dsn, "mysql://")))))
	}
	return dsn
}

// withInterpolation has the driver write a statement's arguments into its
// text, so the statement is one round trip. Without it the driver prepares,
// executes and closes each one, which is three. A DSN that sets
// interpolateParams itself keeps its value, and one whose collation the driver
// refuses beside it is left alone. mysqlConnector decides per connection
// whether the session's charset allows it.
//
// MySQL gives a prepared argument the type of the column beside it, and a
// literal its own. It compares a DECIMAL with an IN list of text literals as
// doubles, so a statement that lists decimals casts each one. It refuses text
// that is no date where it is compared with a DATETIME, and a zero time.Time
// too, where a prepared argument matched nothing or everything. Inside BETWEEN
// such text matches everything instead. A FLOAT column reads back with six
// digits, a DOUBLE with all of them.
func withInterpolation(dsn string) string {
	if strings.Contains(dsn, "interpolateParams=") {
		return dsn
	}
	with := appendDSNParam(dsn, "interpolateParams=true")
	if _, err := mysql.ParseDSN(with); err != nil {
		return dsn
	}
	return with
}

// withClientFoundRows guarantees clientFoundRows=true on a MySQL DSN.
//
// MySQL reports the number of rows an UPDATE *changed*. Postgres and SQL Server
// report the number it *matched*. Callers read RowsAffected == 0 as "no such
// row", so on MySQL an update that writes the values a row already holds would
// be indistinguishable from an update against a row that does not exist, and a
// handler would answer 404 for a row it had just loaded.
//
// The flag makes MySQL count matched rows, which is what every caller already
// assumes and what the other two engines already do.
func withClientFoundRows(dsn string) string {
	if strings.Contains(dsn, "clientFoundRows=") {
		return dsn
	}
	return appendDSNParam(dsn, "clientFoundRows=true")
}

// withParseTime guarantees parseTime=true on a MySQL DSN, rewriting an
// explicit false.
//
// Without it the driver returns DATETIME and TIMESTAMP columns as bytes, and
// every scan into a time.Time fails with "unsupported Scan". The engine boots
// without reading a time, so a URL that lacks the flag starts cleanly and then
// refuses its own setup request.
func withParseTime(dsn string) string {
	base, query, ok := strings.Cut(dsn, "?")
	if !ok {
		return appendDSNParam(dsn, "parseTime=true")
	}
	params := strings.Split(query, "&")
	for i, p := range params {
		if strings.HasPrefix(p, "parseTime=") {
			params[i] = "parseTime=true"
			return base + "?" + strings.Join(params, "&")
		}
	}
	return appendDSNParam(dsn, "parseTime=true")
}

// withUTCLocation holds the MySQL driver's time location at UTC, which is its
// default, by rewriting any loc parameter a DATABASE_URL carries, and pins the
// session time zone to UTC in place of any time_zone the URL names.
//
// A DATETIME column keeps no offset. The driver writes a time.Time as the
// wall clock in its location, and the content read path takes every stored
// datetime to be UTC, because that is the only way three databases can return
// one value. Under loc=Local on a host that is not on UTC, a datetime written
// at 09:30Z would be stored as the host's wall clock and read back hours off.
//
// MySQL evaluates NOW(), CURRENT_TIMESTAMP and column defaults in the session
// zone, which is the server's own unless the session sets one. On a server
// that is not on UTC those times would read back off by its offset, and a
// comparison between a Go time and NOW() would be off by the same amount. The
// driver sends time_zone='+00:00' on every new connection, and the offset form
// needs no time zone tables on the server.
func withUTCLocation(dsn string) string {
	base, query, _ := strings.Cut(dsn, "?")
	var params []string
	if query != "" {
		for _, p := range strings.Split(query, "&") {
			if strings.HasPrefix(p, "time_zone=") {
				continue
			}
			if strings.HasPrefix(p, "loc=") {
				p = "loc=UTC"
			}
			params = append(params, p)
		}
	}
	params = append(params, "time_zone=%27%2B00%3A00%27")
	return base + "?" + strings.Join(params, "&")
}

// withMultiStatements guarantees multiStatements=true on a MySQL DSN.
//
// Migration files hold several statements each, and PluginMigrate executes a
// file per Exec. go-sql-driver/mysql defaults the flag off, so the driver sends
// only the first statement and MySQL rejects the rest as a syntax error at the
// second one. Forcing it here, rather than documenting it, keeps the engine's
// requirement in the engine, so a stock DATABASE_URL migrates.
func withMultiStatements(dsn string) string {
	if strings.Contains(dsn, "multiStatements=") {
		return dsn
	}
	return appendDSNParam(dsn, "multiStatements=true")
}

// engineDir maps an engine to its migrations subdirectory under the root.
// Postgres is shortened to psql to match the folder layout.
func engineDir(engine string) string {
	switch engine {
	case "mysql":
		return "mysql"
	case "mssql":
		return "mssql"
	default:
		return "psql"
	}
}

// applyStatementTimeout appends the engine-appropriate statement timeout
// parameter to the DSN so every connection in the pool enforces it at the
// session level:
//
//   - Postgres: statement_timeout (milliseconds)
//   - MySQL: max_execution_time (milliseconds)
//   - MSSQL: no-op - handled via connector-based SET LOCK_TIMEOUT in ConnectWithOptions
func applyStatementTimeout(dsn, engine string, timeout time.Duration) string {
	ms := timeout.Milliseconds()
	if ms <= 0 {
		return dsn
	}
	switch engine {
	case "postgres":
		return appendDSNParam(dsn, fmt.Sprintf("statement_timeout=%d", ms))
	case "mysql":
		return appendDSNParam(dsn, fmt.Sprintf("max_execution_time=%d", ms))
	default:
		return dsn // MSSQL: connector-based, not DSN-based
	}
}

// appendDSNParam appends a key=value parameter to a DSN, handling the
// first-parameter vs subsequent-parameter separator.
func appendDSNParam(dsn, param string) string {
	if strings.Contains(dsn, "?") {
		return dsn + "&" + param
	}
	return dsn + "?" + param
}

// mssqlConnector opens dsn with LOCK_TIMEOUT set to lockTimeout on every
// session. LOCK_TIMEOUT bounds how long a statement waits for a lock, not how
// long it runs, so callers bound run time with a context. The driver resets
// the session each time the pool hands a connection out again, and the reset
// puts LOCK_TIMEOUT back to -1, which waits forever. SessionInitSQL runs when
// the connection opens and again after every reset, so the limit holds on a
// reused connection too.
func mssqlConnector(dsn string, lockTimeout time.Duration) (*mssql.Connector, error) {
	connector, err := mssql.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	if ms := lockTimeout.Milliseconds(); ms > 0 {
		connector.SessionInitSQL = fmt.Sprintf("SET LOCK_TIMEOUT %d", ms)
	}
	return connector, nil
}

// applyConnectTimeout appends the engine-appropriate connection timeout
// parameter to the DSN so the driver fails fast instead of hanging indefinitely
// when the database is unreachable:
//
//   - Postgres: connect_timeout (seconds)
//   - MySQL: timeout (Go duration string, e.g. "10s")
//   - MSSQL: dial+timeout (milliseconds)
func applyConnectTimeout(dsn, engine string, timeout time.Duration) string {
	if timeout <= 0 {
		return dsn
	}
	switch engine {
	case "postgres":
		return appendDSNParam(dsn, fmt.Sprintf("connect_timeout=%d", int(timeout.Seconds())))
	case "mysql":
		return appendDSNParam(dsn, fmt.Sprintf("timeout=%s", timeout.String()))
	default: // mssql
		return appendDSNParam(dsn, fmt.Sprintf("dial+timeout=%d", timeout.Milliseconds()))
	}
}

// driverNameFor maps an engine identifier to the database/sql driver name its
// driver package registers when blank-imported:
//
//	postgres -> "pgx"       (github.com/jackc/pgx/v5/stdlib)
//	mysql    -> "mysql"     (github.com/go-sql-driver/mysql)
//	mssql    -> "sqlserver" (github.com/microsoft/go-mssqldb)
//
// All three drivers are blank-imported in this file, so sql.Open works for
// every supported engine.
func driverNameFor(engine string) string {
	switch engine {
	case "mysql":
		return "mysql"
	case "mssql":
		return "sqlserver"
	default:
		return "pgx"
	}
}

// ConnectReplica opens a separate read-only connection pool for the replica DSN
// and attaches it to the given DB. When replicaDSN is empty, this is a no-op
//
//	-- QuerierRO will fall back to the primary pool.
//
// The replica pool is sized independently (replicaMaxConns) and shares the
// same dialect + engine as the primary. A ping is issued to fail fast on a
// bad DSN.
func ConnectReplica(ctx context.Context, pool DB, replicaDSN string, replicaMaxConns int32) error {
	if replicaDSN == "" {
		return nil
	}
	s, ok := pool.(*sqlDB)
	if !ok {
		return fmt.Errorf("connect replica: pool is not *sqlDB")
	}
	engine := EngineFromDSN(replicaDSN)
	if engine != s.dialect.Name() {
		return fmt.Errorf("connect replica: replica engine %q does not match primary engine %q", engine, s.dialect.Name())
	}
	replicaDSN = applyConnectTimeout(replicaDSN, engine, 10*time.Second)
	replicaDSN = applyStatementTimeout(replicaDSN, engine, 30*time.Second)

	// MSSQL: same lock limit as ConnectWithOptions.
	var db *sql.DB
	switch engine {
	case "mssql":
		connector, err := mssqlConnector(replicaDSN, 30*time.Second)
		if err != nil {
			return fmt.Errorf("mssql replica connector: %w", err)
		}
		db = sql.OpenDB(mssqlCancelConnector{connector})
	default:
		connector, err := connectorForDSN(engine, driverDSN(engine, replicaDSN))
		if err != nil {
			return fmt.Errorf("open replica: %w", err)
		}
		db = sql.OpenDB(connector)
	}
	if replicaMaxConns > 0 {
		db.SetMaxOpenConns(int(replicaMaxConns))
		db.SetMaxIdleConns(int(replicaMaxConns))
	}
	// The primary's default lifetimes, so a replica connection does not
	// outlive a failover that moves the replica's address.
	db.SetConnMaxLifetime(1 * time.Hour)
	db.SetConnMaxIdleTime(5 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return fmt.Errorf("ping replica: %w", err)
	}
	s.replica = db
	return nil
}
