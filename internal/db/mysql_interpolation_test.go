package db_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// mysqlPools opens every kind of pool the engine reads and writes MySQL
// through, on one database.
func mysqlPools(t *testing.T, dsn string) map[string]*sql.DB {
	t.Helper()
	ctx := context.Background()
	primary, err := db.Connect(ctx, dsn, 2)
	require.NoError(t, err)
	t.Cleanup(func() { primary.Close() })
	require.NoError(t, db.ConnectReplica(ctx, primary, dsn, 2))
	guard, err := db.NewDMLGuardDB(ctx, "mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { guard.Close() })
	lock, err := db.NewLockDB(ctx, "mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { lock.Close() })
	return map[string]*sql.DB{"primary": primary.SQLDB(), "replica": db.ReplicaDB(primary), "guard": guard, "lock": lock}
}

func mysqlDSN(t *testing.T) string {
	t.Helper()
	if !testdb.ShouldTest("mysql") {
		t.Skip("not a MySQL run")
	}
	_, dsn := testdb.MySQLWithDSN(t)
	return dsn
}

// sessionCount reads one of the session's own statement counters. SHOW takes
// no placeholder, so reading it prepares nothing.
func sessionCount(t *testing.T, conn *sql.Conn, name string) int {
	t.Helper()
	var variable string
	var n int
	require.NoError(t, conn.QueryRowContext(context.Background(), "SHOW SESSION STATUS LIKE '"+name+"'").Scan(&variable, &n))
	return n
}

// preparedBy runs a read and a write with arguments on one connection and
// answers how many statements the server prepared for them.
func preparedBy(t *testing.T, pool *sql.DB) int {
	t.Helper()
	ctx := context.Background()
	conn, err := pool.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	before := sessionCount(t, conn, "Com_stmt_prepare")
	var got string
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT CONCAT(?, ?)", "a", 1).Scan(&got))
	assert.Equal(t, "a1", got)
	_, err = conn.ExecContext(ctx, "DO ?", 1)
	require.NoError(t, err)
	return sessionCount(t, conn, "Com_stmt_prepare") - before
}

func TestMySQL_AStatementWithArgumentsIsOneRoundTrip(t *testing.T) {
	dsn := mysqlDSN(t)
	ctx := context.Background()
	for name, pool := range mysqlPools(t, dsn) {
		t.Run(name, func(t *testing.T) { assert.Zero(t, preparedBy(t, pool)) })
	}
	for name, param := range map[string]string{
		"the operator turned it off":    "&interpolateParams=false",
		"a charset that is not UTF-8":   "&charset=gbk",
		"the same, asked to turn it on": "&charset=gbk&interpolateParams=true",
	} {
		t.Run(name, func(t *testing.T) {
			pool, err := db.Connect(ctx, dsn+param, 1)
			require.NoError(t, err)
			defer pool.Close()
			assert.Positive(t, preparedBy(t, pool.SQLDB()))
		})
	}
}

// hostileValues each end their own quotes under some reading of the text. The
// first two do it where a backslash can be the second byte of a character.
var hostileValues = []any{
	"中' UNION SELECT 'INJECTED' LIMIT 1,1 -- ",
	"\xbf' UNION SELECT 'INJECTED' LIMIT 1,1 -- ",
	"中'); DROP TABLE injection_probe; -- ",
	"'); DROP TABLE injection_probe; -- ",
	"\\'); DROP TABLE injection_probe; -- ",
	"\\",
	"' OR '1'='1",
	"\"); DROP TABLE injection_probe; #",
	"*/ DROP TABLE injection_probe; /*",
	"?'), (?); DROP TABLE injection_probe; -- ",
}

// plainValues are one of each kind of argument, with the text and the bytes a
// charset narrower than utf8mb4 cannot hold.
var plainValues = []any{
	nil, []byte(nil), []byte{}, "", "é", "中", "a😀b", []byte("é"), []byte("a😀b"),
	[]byte{0xff, 0x00, '\'', '\\', 0xc3, 0x1a}, "'\"`\\\x00\n\r\x1a%_?$1;--#/*",
	`{"a": 1}`, []byte(`{"a": "it's \"é\" \\ 😀"}`), json.RawMessage(`{"a": "😀"}`), json.RawMessage(nil),
	true, false, int64(-1 << 63), 1e-7, 1234567.5,
	time.Date(2026, 3, 29, 1, 30, 0, 123456000, time.FixedZone("", 2*3600)),
}

// stored writes v to a column and answers what the column then holds, or the
// number of the error that refused it.
func stored(t *testing.T, pool *sql.DB, column string, v any) string {
	t.Helper()
	ctx := context.Background()
	refused := func(err error) string {
		var answer *mysql.MySQLError
		require.ErrorAs(t, err, &answer)
		return fmt.Sprintf("error %d", answer.Number)
	}
	_, err := pool.ExecContext(ctx, "DELETE FROM argument_probe")
	require.NoError(t, err)
	if _, err := pool.ExecContext(ctx, "INSERT INTO argument_probe ("+column+") VALUES (?) /* ? */ -- ?", v); err != nil {
		return refused(err)
	}
	var held, echoed sql.NullString
	require.NoError(t, pool.QueryRowContext(ctx, "SELECT HEX(CAST("+column+" AS BINARY)) FROM argument_probe").Scan(&held), "one row, one value")
	if err := pool.QueryRowContext(ctx, "SELECT "+column+" FROM argument_probe WHERE "+column+" = ?", v).Scan(&echoed); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return held.String + " then " + refused(err)
	}
	return fmt.Sprintf("%v found %v", held, echoed)
}

const probeTables = "CREATE TABLE injection_probe (id INT); CREATE TABLE argument_probe (txt TEXT CHARACTER SET utf8mb4, doc JSON, raw VARBINARY(200), num DECIMAL(30,8), at DATETIME(6))"

// requireStoredAsPrepared holds an engine pool to what a server-side prepared
// statement does with the same value in the same kind of session.
func requireStoredAsPrepared(t *testing.T, engine *sql.DB, dsn string) {
	t.Helper()
	prepared, err := sql.Open("mysql", db.DriverDSN("mysql", strings.ReplaceAll(dsn, "&interpolateParams=true", "")))
	require.NoError(t, err)
	defer prepared.Close()
	prepared.SetMaxOpenConns(1)
	for _, v := range slices.Concat(hostileValues, plainValues) {
		columns := []string{"txt", "doc", "raw"}
		switch v.(type) {
		case time.Time:
			columns = []string{"at"}
		case float64, bool, int64:
			columns = []string{"num"}
		}
		for _, column := range columns {
			assert.Equal(t, stored(t, prepared, column, v), stored(t, engine, column, v), "%T %q in %s", v, v, column)
		}
	}
	var n int
	require.NoError(t, engine.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM injection_probe").Scan(&n), "a value ran as a statement")
}

func TestMySQL_AValueIsStoredAsAPreparedStatementStoresIt(t *testing.T) {
	dsn := mysqlDSN(t)
	ctx := context.Background()
	setup, err := db.Connect(ctx, dsn, 1)
	require.NoError(t, err)
	defer setup.Close()
	_, err = setup.Exec(ctx, probeTables)
	require.NoError(t, err)

	for name, param := range map[string]string{
		"no option":                "",
		"turned on":                "&interpolateParams=true",
		"no backslash escapes":     "&sql_mode=%27NO_BACKSLASH_ESCAPES%27",
		"ansi quotes":              "&sql_mode=%27ANSI_QUOTES%27",
		"utf8mb4":                  "&charset=utf8mb4",
		"utf8":                     "&charset=utf8",
		"utf8 turned off":          "&charset=utf8&interpolateParams=false",
		"utf8 collation":           "&collation=utf8_general_ci",
		"latin1 turned on":         "&charset=latin1&interpolateParams=true",
		"gbk turned on":            "&charset=gbk&interpolateParams=true",
		"gbk as a fallback":        "&charset=nosuch,gbk&interpolateParams=true",
		"gbk collation":            "&collation=gbk_chinese_ci",
		"gbk for the client alone": "&Character_Set_Client=gbk",
		"utf8 for the literals":    "&character_set_connection=utf8mb3",
	} {
		t.Run(name, func(t *testing.T) {
			pool, err := db.Connect(ctx, dsn+param, 1)
			require.NoError(t, err)
			defer pool.Close()
			requireStoredAsPrepared(t, pool.SQLDB(), dsn+param)
		})
	}
}

// The driver sends a DSN's session settings in a random order, so one that
// hides a charset in another setting's value takes effect on some connections.
func TestMySQL_ACharsetHiddenInTheDSNOpensNoQuote(t *testing.T) {
	dsn := mysqlDSN(t)
	ctx := context.Background()
	setup, err := db.Connect(ctx, dsn, 1)
	require.NoError(t, err)
	defer setup.Close()
	_, err = setup.Exec(ctx, probeTables)
	require.NoError(t, err)
	gbk := 0
	for range 20 {
		pool, err := db.Connect(ctx, dsn+"&sql_mode=%27%27%2Ccharacter_set_client%3Dgbk", 1)
		require.NoError(t, err)
		var charset string
		require.NoError(t, pool.SQLDB().QueryRowContext(ctx, "SELECT @@character_set_client").Scan(&charset))
		if charset == "gbk" {
			gbk++
		}
		for _, v := range hostileValues {
			_, _ = pool.SQLDB().ExecContext(ctx, "INSERT INTO argument_probe (raw) VALUES (?)", v) // refused or stored, never run
		}
		pool.Close()
	}
	assert.Positive(t, gbk, "the setting never took effect")
	var n int
	require.NoError(t, setup.SQLDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM injection_probe").Scan(&n), "a value ran as a statement")
}

// A server can put a session on a charset the driver did not ask for.
// init_connect does it for every account but an administrator's.
func TestMySQL_AServerThatForcesACharsetChangesNoValue(t *testing.T) {
	if !testdb.ShouldTest("mysql") {
		t.Skip("not a MySQL run")
	}
	_, dsn := testdb.OwnServer(t, "mysql") // it sets a global variable
	ctx := context.Background()
	admin, err := db.Connect(ctx, dsn, 1)
	require.NoError(t, err)
	defer admin.Close()
	for _, q := range []string{
		probeTables,
		"CREATE USER IF NOT EXISTS 'charset_probe'@'%' IDENTIFIED BY 'secret'",
		"GRANT ALL PRIVILEGES ON `mysqltest%`.* TO 'charset_probe'@'%'",
	} {
		_, err = admin.Exec(ctx, q)
		require.NoError(t, err)
	}
	defer func() {
		_, err := admin.Exec(ctx, "SET GLOBAL init_connect = ''")
		assert.NoError(t, err)
		_, err = admin.Exec(ctx, "DROP USER 'charset_probe'@'%'")
		assert.NoError(t, err)
	}()
	probe := strings.Replace(dsn, "root:", "charset_probe:", 1)
	for _, charset := range []string{"gbk", "latin1", "utf8mb3"} {
		t.Run(charset, func(t *testing.T) {
			_, err := admin.Exec(ctx, "SET GLOBAL init_connect = 'SET NAMES "+charset+"'")
			require.NoError(t, err)
			for name, pool := range mysqlPools(t, probe) {
				var got string
				require.NoError(t, pool.QueryRowContext(ctx, "SELECT @@character_set_client").Scan(&got))
				require.Equal(t, charset, got, "%s: the server did not force its charset", name)
				if name == "primary" || name == "replica" { // the other two refuse writes
					requireStoredAsPrepared(t, pool, probe)
				}
				assert.Positive(t, preparedBy(t, pool), name)
			}
		})
	}
}

// PostgreSQL refuses text that is no date, and the caller reads a 422.
func TestMySQL_TextThatIsNoDateIsTheCallersMistake(t *testing.T) {
	pool, err := db.Connect(context.Background(), mysqlDSN(t), 1)
	require.NoError(t, err)
	defer pool.Close()
	var n int
	err = pool.SQLDB().QueryRow("SELECT COUNT(*) FROM sys_users WHERE created_at >= ?", "abc").Scan(&n)
	require.Error(t, err)
	w := httptest.NewRecorder()
	httpx.StoreError(w, httptest.NewRequest(http.MethodGet, "/", nil), err, "list users")
	assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
}
