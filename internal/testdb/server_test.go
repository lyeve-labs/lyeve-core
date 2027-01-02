//go:build !mutest

package testdb

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/lyeve-labs/lyeve-core/internal/testdialect"
)

// Each test labels its containers with a key of its own. The real label
// would offer them to every test binary on the machine.

// labeledOnly is a harness that looks for its own label, whatever image the
// run names.
func labeledOnly(t *testing.T, label string) *harness {
	t.Helper()
	t.Setenv(imageVariable("postgres"), "")
	return newPostgres(label, newRunID())
}

// noStart is a harness that fails the test when it starts a container.
func noStart(t *testing.T, label string) *harness {
	t.Helper()
	h := labeledOnly(t, label)
	h.start = func(context.Context) (testcontainers.Container, error) {
		t.Error("the run started a container of its own")
		return nil, assert.AnError
	}
	t.Cleanup(func() { _ = h.leave() })
	return h
}

// silent starts a container that carries the label and publishes the port,
// where nothing listens.
func silent(t *testing.T, label string) testcontainers.Container {
	t.Helper()
	return labeled(t, label, "sleep 300")
}

// labeled starts a container that carries the label, publishes the port and
// runs a shell command.
func labeled(t *testing.T, label, command string) testcontainers.Container {
	t.Helper()
	testdialect.Require(t, "postgres")
	ctr, err := testcontainers.Run(context.Background(), "postgres:16-alpine",
		testcontainers.WithEntrypoint("sh", "-c", command),
		testcontainers.WithEnv(map[string]string{"POSTGRES_PASSWORD": "secret"}),
		testcontainers.WithExposedPorts("5432/tcp"),
		testcontainers.WithLabels(map[string]string{label: "postgres"}))
	testcontainers.CleanupContainer(t, ctr, testcontainers.StopTimeout(0))
	require.NoError(t, err)
	return ctr
}

func nameOf(t *testing.T, ctr testcontainers.Container) string {
	t.Helper()
	inspect, err := ctr.Inspect(context.Background())
	require.NoError(t, err)
	return inspect.Name[1:]
}

func TestHarness_UsesTheRunningLabeledServer(t *testing.T) {
	testdialect.Require(t, "postgres")
	ctx := context.Background()
	label := "testdb.found." + newRunID()
	ctr, err := postgres.Run(ctx, "postgres:16-alpine",
		append(postgresContainerOptions(), testcontainers.WithLabels(map[string]string{label: "postgres"}))...)
	testcontainers.CleanupContainer(t, ctr)
	require.NoError(t, err)
	port, err := ctr.MappedPort(ctx, "5432")
	require.NoError(t, err)

	h := noStart(t, label)
	s := h.shared(t)
	assert.Equal(t, port.Port(), s.port)
	d, _ := postgresOn(t, s, 1)
	var name string
	require.NoError(t, d.SQLDB().QueryRowContext(ctx,
		"SELECT current_database() FROM sys_users HAVING COUNT(*) = 0").Scan(&name), "the core migrations are applied")
	assert.Equal(t, h.run, runOf(name), "the database %s names its run", name)

	// A second run on the same server neither collides with the first nor
	// takes its databases.
	second := noStart(t, label)
	postgresOn(t, second.shared(t), 1)
	require.NoError(t, d.Ping(ctx))

	// The session that marks a run names the checkout it works in.
	var sessions int
	require.NoError(t, d.SQLDB().QueryRowContext(ctx,
		"SELECT COUNT(*) FROM pg_stat_activity WHERE application_name = left($1, 63)", ownContainerName("postgres")).Scan(&sessions))
	assert.Equal(t, 2, sessions)

	// A test that needs a server to itself gets the binary's container, with
	// a labeled server running.
	started := 0
	h.start = func(context.Context) (testcontainers.Container, error) { started++; return ctr, nil }
	h.setup = nil
	h.owned(t)
	h.owned(t)
	assert.Equal(t, 1, started, "containers started for the tests that need their own server")
}

func TestHarness_StartsItsOwnContainerWhenNoneIsLabeled(t *testing.T) {
	h := labeledOnly(t, "testdb.none."+newRunID())
	h.setup = nil
	ctr := silent(t, "testdb.unread")
	started := 0
	h.start = func(context.Context) (testcontainers.Container, error) { started++; return ctr, nil }
	s := h.shared(t)
	assert.Equal(t, 1, started)
	assert.Same(t, s, h.owned(t), "one container serves both kinds of test")
	assert.Equal(t, 1, started)
}

func TestHarness_RefusesTwoLabeledServers(t *testing.T) {
	label := "testdb.two." + newRunID()
	first, second := nameOf(t, silent(t, label)), nameOf(t, silent(t, label))
	_, err := noStart(t, label).pick(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), first)
	assert.Contains(t, err.Error(), second)
}

// A labeled server that is still starting gets its time.
func TestHarness_WaitsForALabeledServerThatIsStarting(t *testing.T) {
	label := "testdb.late." + newRunID()
	labeled(t, label, "sleep 2; exec docker-entrypoint.sh postgres")
	h := noStart(t, label)
	h.setup = nil
	s, err := h.pick(context.Background())
	require.NoError(t, err)
	require.NoError(t, s.alive(context.Background()))
}

// A labeled server that goes away while a run waits for it is no server.
func TestHarness_StartsItsOwnContainerWhenTheLabeledOneGoesAway(t *testing.T) {
	label := "testdb.gone." + newRunID()
	ctr := silent(t, label)
	h := labeledOnly(t, label)
	h.setup = nil
	other := silent(t, "testdb.unread")
	h.start = func(context.Context) (testcontainers.Container, error) { return other, nil }
	stopped := make(chan error, 1)
	time.AfterFunc(time.Second, func() {
		stopped <- ctr.Terminate(context.Background(), testcontainers.StopTimeout(0))
	})
	s, err := h.pick(context.Background())
	require.NoError(t, <-stopped)
	require.NoError(t, err)
	assert.Same(t, other, s.ctr)
}

// A labeled server that never answers fails the test instead of being
// replaced.
func TestHarness_FailsOnALabeledServerThatRefusesConnections(t *testing.T) {
	label := "testdb.refused." + newRunID()
	name := nameOf(t, silent(t, label))
	h := noStart(t, label)
	h.wait = 1500 * time.Millisecond
	began := time.Now()
	_, err := h.pick(context.Background())
	require.Error(t, err)
	assert.GreaterOrEqual(t, time.Since(began), h.wait, "it gave up before the deadline")
	assert.Contains(t, err.Error(), name)
	assert.Contains(t, err.Error(), "no connection within 1.5s")
}

// A run that names an image tests that image, whatever server is running.
func TestHarness_StartsTheImageARunNames(t *testing.T) {
	label := "testdb.image." + newRunID()
	ctr := silent(t, label)
	t.Setenv("CI_IMAGE_POSTGRES", "postgres:18-alpine")
	h := newPostgres(label, newRunID())
	h.setup = nil
	started := 0
	h.start = func(context.Context) (testcontainers.Container, error) { started++; return ctr, nil }
	h.shared(t)
	assert.Equal(t, 1, started)
}

// runsOn lets a test join runs to the container this binary started. The
// binary is marked alive there first, because its own databases are on it.
func runsOn(t *testing.T, own *harness, make func(label, run string) *harness) func(run string) (*harness, *server, error) {
	t.Helper()
	addr := own.owned(t).serverAddr
	join := func(run string) (*harness, *server, error) {
		h := make("", run)
		h.setup = nil
		s, err := h.join(context.Background(), addr)
		if err == nil {
			t.Cleanup(func() { _ = s.mark.end() })
		}
		return h, s, err
	}
	// The server frees this binary's lock from an earlier test once it sees
	// that connection end.
	require.Eventually(t, func() bool { _, _, err := join(runID); return err == nil }, 30*time.Second, 200*time.Millisecond)
	return join
}

// A run drops the databases of runs that ended, and only those: not a live
// run's, and not one whose name the harness did not make.
func TestSweep_DropsWhatEndedRunsLeft(t *testing.T) {
	cases := []struct {
		own    *harness
		make   func(label, run string) *harness
		prefix string
	}{
		{pg, newPostgres, "pgtest"},
		{mysqlDB, newMySQL, "mysqltest"},
		{mssqlDB, newMSSQL, "mssqltest"},
	}
	for _, c := range cases {
		t.Run(c.own.dialect, func(t *testing.T) {
			ctx := context.Background()
			addr := c.own.owned(t).serverAddr
			join := runsOn(t, c.own, c.make)
			_, ended, err := join("dead0001")
			require.NoError(t, err)
			_, live, err := join("a11fe001")
			require.NoError(t, err)
			next, _, err := join("0e470001")
			require.NoError(t, err)

			admin, err := sql.Open(c.own.driver, c.own.adminDSN(addr))
			require.NoError(t, err)
			t.Cleanup(func() { _ = admin.Close() })
			gone := []string{ended.dbName(c.prefix), ended.dbName(c.prefix), ended.dbName("tenant_test_acme")}
			if c.own.dialect == "postgres" {
				gone = append(gone, "pgtpl_dead0001")
			}
			kept := []string{
				live.dbName(c.prefix),
				c.prefix + "_1", c.prefix + "_dead0001", c.prefix + "_dead0001_1_copy",
				"my_" + c.prefix + "_dead0001_1", "tenant_dead0001_1", "tenant_acme_dead0001",
			}
			for _, name := range append(slices.Clone(gone), kept...) {
				_, err := admin.ExecContext(ctx, "CREATE DATABASE "+name)
				require.NoError(t, err, name)
				t.Cleanup(func() { _ = c.own.drop(ctx, admin, name) })
			}
			databases := func() []string {
				rows, err := admin.QueryContext(ctx, c.own.locks.databases)
				require.NoError(t, err)
				defer rows.Close()
				var names []string
				for rows.Next() {
					var name string
					var used int
					require.NoError(t, rows.Scan(&name, &used))
					names = append(names, name)
				}
				require.NoError(t, rows.Err())
				return names
			}

			require.NoError(t, next.sweep(ctx, addr))
			assert.Subset(t, databases(), append(slices.Clone(gone), kept...), "every run is alive")

			// The server frees the lock once it sees the connection end.
			require.NoError(t, ended.mark.end())
			require.Eventually(t, func() bool {
				require.NoError(t, next.sweep(ctx, addr))
				left := databases()
				return !slices.ContainsFunc(gone, func(n string) bool { return slices.Contains(left, n) })
			}, 30*time.Second, 200*time.Millisecond, "the ended run's databases are still there")
			assert.Subset(t, databases(), kept)
		})
	}
}

// Two runs with one id would drop and overwrite each other's databases.
func TestJoin_RefusesAnIDAnotherRunHolds(t *testing.T) {
	join := runsOn(t, pg, newPostgres)
	_, _, err := join("5a5a0001")
	require.NoError(t, err)
	_, _, err = join("5a5a0001")
	require.ErrorContains(t, err, "another run holds the id 5a5a0001")
}

// A server that recovers from a crash ends every session and keeps the
// databases. The run goes on, so nobody may drop them.
func TestSweep_LeavesALiveRunThatLostItsLock(t *testing.T) {
	for _, c := range []struct {
		own    *harness
		make   func(label, run string) *harness
		prefix string
	}{
		{pg, newPostgres, "pgtest"},
		{mysqlDB, newMySQL, "mysqltest"},
		{mssqlDB, newMSSQL, "mssqltest"},
	} {
		t.Run(c.own.dialect, func(t *testing.T) {
			ctx := context.Background()
			addr := c.own.owned(t).serverAddr
			join := runsOn(t, c.own, c.make)
			_, live, err := join("a11fe002")
			require.NoError(t, err)
			next, _, err := join("0e470002")
			require.NoError(t, err)
			admin, err := sql.Open(c.own.driver, c.own.adminDSN(addr))
			require.NoError(t, err)
			t.Cleanup(func() { _ = admin.Close() })
			name := live.dbName(c.prefix)
			_, err = admin.ExecContext(ctx, "CREATE DATABASE "+name)
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.own.drop(ctx, admin, name) })
			left := func() []string {
				conn, err := admin.Conn(ctx)
				require.NoError(t, err)
				defer conn.Close()
				runs, err := next.leftBehind(ctx, conn)
				require.NoError(t, err)
				return runs["a11fe002"]
			}

			// A test is in its database when the lock goes.
			d, err := inDatabase(c.own, addr, name)
			require.NoError(t, err)
			t.Cleanup(func() { _ = d.Close() })
			require.NoError(t, d.PingContext(ctx))
			endSession(t, c.own, admin, live.mark.conn)
			require.NoError(t, next.sweep(ctx, addr))
			require.NoError(t, d.PingContext(ctx), "the sweep dropped the database a test works in")

			// A sweep that listed the databases before the test came back
			// looks again before it drops one, and gives the lock back.
			sweeper, err := sql.Open(c.own.driver, c.own.adminDSN(addr))
			require.NoError(t, err)
			t.Cleanup(func() { _ = sweeper.Close() })
			sweeper.SetMaxIdleConns(-1)
			require.NoError(t, next.sweepRun(ctx, sweeper, "a11fe002"))
			require.NoError(t, d.PingContext(ctx), "the sweep trusted its old list")

			// The next database the run creates takes the lock back.
			require.NoError(t, live.alive(ctx))
			require.NoError(t, d.Close())
			require.Eventually(t, func() bool { return len(left()) == 1 }, 30*time.Second, 100*time.Millisecond, "no session is in it now")
			require.NoError(t, next.sweep(ctx, addr))
			assert.Equal(t, []string{name}, left(), "the run holds its lock again")
		})
	}
}

// A run whose lock stays away fails the test that needs it, asks once for
// each test after that, and goes on when it gets the lock back.
func TestHold_GoesOnOnceTheLockIsBack(t *testing.T) {
	ctx := context.Background()
	addr := pg.owned(t).serverAddr
	join := runsOn(t, pg, newPostgres)
	h, live, err := join("a11fe003")
	require.NoError(t, err)
	h.wait = 1500 * time.Millisecond
	admin, err := sql.Open(pg.driver, pg.adminDSN(addr))
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	endSession(t, pg, admin, live.mark.conn)
	var other *server
	require.Eventually(t, func() bool {
		_, other, err = join("a11fe003")
		return err == nil
	}, 30*time.Second, 50*time.Millisecond, "the ended session still holds the lock")

	began := time.Now()
	require.ErrorContains(t, live.alive(ctx), "another run holds the id a11fe003")
	assert.GreaterOrEqual(t, time.Since(began), h.wait, "it gave up before the deadline")
	began = time.Now()
	require.Error(t, live.alive(ctx))
	assert.Less(t, time.Since(began), h.wait, "it waited the whole time again")

	require.NoError(t, other.mark.end())
	require.Eventually(t, func() bool { return live.alive(ctx) == nil }, 30*time.Second, 50*time.Millisecond)
}

// inDatabase opens a pool on one database of a server.
func inDatabase(h *harness, addr serverAddr, name string) (*sql.DB, error) {
	dsn := map[string]func(serverAddr, string) string{"postgres": pgDSN, "mysql": mysqlDSN, "mssql": mssqlDSN}[h.dialect]
	return sql.Open(h.driver, dsn(addr, name))
}

// endSession ends one session from the server's side.
func endSession(t *testing.T, h *harness, admin *sql.DB, conn *sql.Conn) {
	t.Helper()
	ctx := context.Background()
	q := map[string][2]string{
		"postgres": {"SELECT pg_backend_pid()", "SELECT pg_terminate_backend(%d)"},
		"mysql":    {"SELECT CONNECTION_ID()", "KILL %d"},
		"mssql":    {"SELECT @@SPID", "KILL %d"},
	}[h.dialect]
	var id int64
	require.NoError(t, conn.QueryRowContext(ctx, q[0]).Scan(&id))
	_, err := admin.ExecContext(ctx, fmt.Sprintf(q[1], id))
	require.NoError(t, err)
}

// OwnServer never hands out the labeled server.
func TestOwnServer_IsTheBinarysContainer(t *testing.T) {
	testdialect.Require(t, "postgres")
	own := pg.owned(t)
	label := "testdb.own." + newRunID()
	silent(t, label)
	shared := pg
	t.Cleanup(func() { pg = shared })
	pg = labeledOnly(t, label)
	pg.wait = time.Second
	pg.start = func(context.Context) (testcontainers.Container, error) { return own.ctr, nil }
	_, dsn := OwnServer(t, "postgres")
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	assert.Equal(t, own.port, u.Port())
}
