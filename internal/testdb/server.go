package testdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"

	"github.com/lyeve-labs/lyeve-core/internal/testdialect"
)

// serverLabel marks a running container as a database server any test run may
// use. Its value is the dialect.
const serverLabel = "com.lyeve.testdb.server"

// harness holds one dialect's servers for this test binary: the one its
// tests share, and the container the binary starts itself. They are the same
// server unless a labeled one was already running.
type harness struct {
	dialect string
	driver  string
	port    string // the port the server listens on inside its container
	label   string
	run     string
	// wait bounds how long a server that was found running may refuse
	// connections.
	wait time.Duration
	// user and passwords name the environment variables that hold the
	// administrator's account, and admin is the name when no variable does.
	user      string
	admin     string
	passwords []string
	// start starts the binary's own container.
	start func(ctx context.Context) (testcontainers.Container, error)
	// adminDSN connects as the administrator, to no test database.
	adminDSN func(a serverAddr) string
	// named adds the name a session shows itself under to a DSN.
	named func(dsn, name string) string
	locks lockSQL
	// drop removes a test database and ends the sessions still in it.
	drop func(ctx context.Context, c execer, name string) error
	// setup prepares a server once, before the first database. Nil for none.
	setup func(ctx context.Context, s *server) error

	picked, own onceServer
}

type onceServer struct {
	once sync.Once
	s    *server
	err  error
}

// server is a database server this run creates its databases on.
type server struct {
	serverAddr
	run   string
	ready readyQueue
	// tplName and ddlApplied are the Postgres template and the number of
	// registered DDL entries it carries. A database cloned from it runs only
	// the entries registered later.
	tplName    string
	ddlApplied int
	// unmark ends the session that marks this run as alive. It is nil on the
	// binary's own container, which no other run looks at.
	unmark func() error
	// ctr is the binary's own container. It stays referenced because the
	// goroutine that keeps the container alive reads as leaked without it.
	ctr testcontainers.Container
}

// serverAddr is where a server answers, and its administrator's account.
type serverAddr struct {
	host, port, user, password string
}

func (a serverAddr) hostPort() string { return net.JoinHostPort(a.host, a.port) }

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// shared returns the server this binary's tests share: a running one that
// carries the label, or the binary's own container when there is none. A
// labeled server that does not answer fails the test. Starting a container in
// its place would hide a broken server behind a slower run.
func (h *harness) shared(t testing.TB) *server {
	t.Helper()
	testdialect.Require(t, h.dialect)
	s, err := h.pick(context.Background())
	if err != nil {
		t.Fatalf("shared %s server: %v", h.dialect, err)
	}
	return s
}

// owned returns the container this binary started, whatever else is running.
func (h *harness) owned(t testing.TB) *server {
	t.Helper()
	testdialect.Require(t, h.dialect)
	s, err := h.startOwn(context.Background())
	if err != nil {
		t.Fatalf("own %s server: %v", h.dialect, err)
	}
	return s
}

func (h *harness) pick(ctx context.Context) (*server, error) {
	h.picked.once.Do(func() {
		// A run that names an image tests that image, which only its own
		// container is sure to run.
		if os.Getenv(imageVariable(h.dialect)) != "" {
			h.picked.s, h.picked.err = h.startOwn(ctx)
			return
		}
		name, addr, err := h.find(ctx)
		switch {
		case err != nil:
			h.picked.err = err
		case name == "":
			h.picked.s, h.picked.err = h.startOwn(ctx)
		default:
			h.picked.s, h.picked.err = h.join(ctx, addr)
			if h.picked.err != nil {
				h.picked.err = fmt.Errorf("container %s: %w", name, h.picked.err)
			}
		}
	})
	return h.picked.s, h.picked.err
}

func (h *harness) startOwn(ctx context.Context) (*server, error) {
	h.own.once.Do(func() {
		h.own.s, h.own.err = func() (*server, error) {
			ctr, err := h.start(ctx)
			if err != nil {
				return nil, err
			}
			docker, err := testcontainers.NewDockerProvider()
			if err != nil {
				return nil, err
			}
			defer docker.Close()
			addr, err := h.addrOf(ctx, docker, ctr.GetContainerID())
			if err != nil {
				return nil, err
			}
			return h.prepare(ctx, &server{serverAddr: addr, run: h.run, ctr: ctr})
		}()
	})
	return h.own.s, h.own.err
}

func (h *harness) prepare(ctx context.Context, s *server) (*server, error) {
	if h.setup == nil {
		return s, nil
	}
	return s, h.setup(ctx, s)
}

// find looks for the running container labeled for this dialect and returns
// its name and address. The name is empty when there is none.
func (h *harness) find(ctx context.Context) (string, serverAddr, error) {
	docker, err := testcontainers.NewDockerProvider()
	if err != nil {
		return "", serverAddr{}, err
	}
	defer docker.Close()
	label := h.label + "=" + h.dialect
	list, err := docker.Client().ContainerList(ctx, client.ContainerListOptions{
		Filters: make(client.Filters).Add("label", label),
	})
	if err != nil {
		return "", serverAddr{}, fmt.Errorf("list containers labeled %s: %w", label, err)
	}
	if len(list.Items) == 0 {
		return "", serverAddr{}, nil
	}
	names := make([]string, 0, len(list.Items))
	for _, c := range list.Items {
		names = append(names, strings.TrimPrefix(strings.Join(c.Names, " "), "/"))
	}
	if len(names) > 1 {
		return "", serverAddr{}, fmt.Errorf("%d running containers are labeled %s, and only one may be: %s",
			len(names), label, strings.Join(names, ", "))
	}
	addr, err := h.addrOf(ctx, docker, list.Items[0].ID)
	if err != nil {
		return "", serverAddr{}, fmt.Errorf("container %s: %w", names[0], err)
	}
	return names[0], addr, nil
}

// addrOf reads a container's published address and its administrator's
// account. A port published on every address is reached at the Docker
// daemon's host, which in a CI job is not this one.
func (h *harness) addrOf(ctx context.Context, docker *testcontainers.DockerProvider, id string) (serverAddr, error) {
	res, err := docker.Client().ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return serverAddr{}, err
	}
	env := map[string]string{}
	for _, pair := range res.Container.Config.Env {
		name, value, _ := strings.Cut(pair, "=")
		env[name] = value
	}
	a := serverAddr{user: h.admin}
	if env[h.user] != "" {
		a.user = env[h.user]
	}
	for _, name := range h.passwords {
		if a.password == "" {
			a.password = env[name]
		}
	}
	for port, bindings := range res.Container.NetworkSettings.Ports {
		if port.String() != h.port+"/tcp" || len(bindings) == 0 {
			continue
		}
		a.port = bindings[0].HostPort
		if ip := bindings[0].HostIP; ip.IsValid() && !ip.IsUnspecified() {
			a.host = ip.String()
			return a, nil
		}
		a.host, err = docker.DaemonHost(ctx)
		return a, err
	}
	return serverAddr{}, fmt.Errorf("port %s is not published", h.port)
}

// join makes this run a user of a server other runs share: it waits until the
// server answers, marks the run alive and drops what dead runs left.
func (h *harness) join(ctx context.Context, addr serverAddr) (*server, error) {
	admin, err := sql.Open(h.driver, h.named(h.adminDSN(addr), ownContainerName(h.dialect)))
	if err != nil {
		return nil, err
	}
	conn, err := h.answered(ctx, admin)
	if err != nil {
		_ = admin.Close()
		return nil, err
	}
	// A pool leaves a connection in use open when it closes.
	unmark := func() error { return errors.Join(conn.Close(), admin.Close()) }
	if err := h.markAlive(ctx, conn); err != nil {
		return nil, errors.Join(err, unmark())
	}
	// What a dead run left costs memory and breaks nothing, so a database
	// that cannot be dropped is reported and fails no test.
	if err := h.sweep(ctx, addr); err != nil {
		slog.Warn("test databases of runs that ended were not all dropped", "dialect", h.dialect, "error", err)
	}
	return h.prepare(ctx, &server{serverAddr: addr, run: h.run, unmark: unmark})
}

// answered returns a connection once the server gives one. A server that
// started a moment ago refuses connections until it is ready.
func (h *harness) answered(ctx context.Context, admin *sql.DB) (*sql.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, h.wait)
	defer cancel()
	var last error
	for {
		conn, err := admin.Conn(ctx)
		if err == nil {
			if err = conn.PingContext(ctx); err == nil {
				return conn, nil
			}
			_ = conn.Close()
		}
		if last == nil || ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("no connection within %s: %w", h.wait, last)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// leave closes the connection that marks this run as alive, after which
// another run may drop its databases.
func (h *harness) leave() error {
	if h.picked.s == nil || h.picked.s.unmark == nil {
		return nil
	}
	return h.picked.s.unmark()
}

// LeaveServers ends this run's use of any server it shares with other runs,
// which may drop its databases from then on. A TestMain calls it after its
// tests and before it lists the goroutines still running, because the
// connection held until then would read as a leak.
func LeaveServers() error {
	return errors.Join(pg.leave(), mysqlDB.leave(), mssqlDB.leave())
}
