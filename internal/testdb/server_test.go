//go:build !mutest

package testdb

import (
	"context"
	"database/sql"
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

// noStart is a harness that fails the test when it starts a container.
func noStart(t *testing.T, label string) *harness {
	t.Helper()
	h := newPostgres(label, newRunID())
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
	testdialect.Require(t, "postgres")
	ctr, err := testcontainers.Run(context.Background(), "postgres:16-alpine",
		testcontainers.WithEntrypoint("sleep", "300"),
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
	h := newPostgres("testdb.none."+newRunID(), newRunID())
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

// A labeled server that is still starting gets its time, and one that never
// answers fails the test instead of being replaced.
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
			t.Cleanup(func() { _ = s.unmark() })
		}
		return h, s, err
	}
	_, _, err := join(runID)
	require.NoError(t, err)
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
			gone := []string{ended.dbName(c.prefix), ended.dbName(c.prefix)}
			if c.own.dialect == "postgres" {
				gone = append(gone, "pgtpl_dead0001")
			}
			kept := []string{
				live.dbName(c.prefix),
				c.prefix + "_1", c.prefix + "_dead0001", c.prefix + "_dead0001_1_copy",
				"my_" + c.prefix + "_dead0001_1", "tenant_dead0001_1",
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
					require.NoError(t, rows.Scan(&name))
					names = append(names, name)
				}
				require.NoError(t, rows.Err())
				return names
			}

			require.NoError(t, next.sweep(ctx, addr))
			assert.Subset(t, databases(), append(slices.Clone(gone), kept...), "every run is alive")

			// The server frees the lock once it sees the connection end.
			require.NoError(t, ended.unmark())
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
