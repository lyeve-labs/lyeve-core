package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"time"

	"github.com/google/uuid"
)

// WriteLockName exposes the server-side lock name so a test can ask the
// server whether a session still holds it.
var WriteLockName = writeLockName

// AdminSeatLock is the key the seat guard locks, so a test can hold it.
const AdminSeatLock = adminSeatLock

// MySQLSchemaLockName is the engine's migration lock name on a MySQL
// connection, so a test can compare it with the name the server computed.
var MySQLSchemaLockName = mysqlSchemaLockName

// EnsureMySQLCollation is the boot step that gives a new MySQL database the
// collation the engine's tables need.
var EnsureMySQLCollation = ensureMySQLCollation

// AccountEmailFormLock is the lock the boot rewrite takes, so a test can hold
// it as another replica would.
const AccountEmailFormLock = accountEmailFormLock

// RewriteAccountAddress is the rewrite's single write, given the bytes it read,
// so a test can change the row between that read and the write. It reports
// whether the row took the form.
func RewriteAccountAddress(ctx context.Context, pool DB, column, tenant string, id uuid.UUID, read, form string) (bool, error) {
	outcome, err := rewriteAccountAddress(ctx, pool, column, accountAddressRow{id: id, tenant: tenant, value: read}, form)
	return outcome == addressRewritten, err
}

// AddressRewriteOptions are the connection options of the address rewrite
// that runs before the binary address keys, so a test can read what a
// session opened with them is limited to.
var AddressRewriteOptions = addressRewriteOptions

// MSSQLCancelConnector is the connector the engine's SQL Server pools open
// through, so a test can drive its connections without database/sql.
func MSSQLCancelConnector(dsn string) (driver.Connector, error) {
	c, err := mssqlConnector(dsn, 30*time.Second)
	if err != nil {
		return nil, err
	}
	return mssqlCancelConnector{c}, nil
}

// MySQLStopStatement is the statement that stops what conn's session runs.
func MySQLStopStatement(conn *sql.Conn) string {
	var stop string
	_ = conn.Raw(func(c any) error {
		stop = c.(*mysqlConn).stop
		return nil
	})
	return stop
}

// The migration lock and the connection setup Migrate takes it on, so a test
// in package db_test can race two callers against a harness database.
var (
	WaitForMigrationLock = waitForMigrationLock
	TryMigrationLock     = tryMigrationLock
	DriverNameFor        = driverNameFor
	DriverDSN            = driverDSN
)

// MigrationLockPoll is the gap between acquisition attempts.
const MigrationLockPoll = migrationLockPoll

// TenantConnForStatement hands out the request's connection as a query does,
// and StatementSent ends that, so a test can stand between the two.
var (
	TenantConnForStatement = tenantConn
	StatementSent          = (*LazyTenantConn).sent
)

// ReplicaDB is the read replica's own pool.
func ReplicaDB(pool DB) *sql.DB { return pool.(*sqlDB).replica }
