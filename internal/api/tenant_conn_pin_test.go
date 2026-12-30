package api

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

// pinPoolSize is the pool every test here runs on. One idle stream per
// tenant in four tenants is enough to hold all of it if a stream keeps the
// connection its request was scoped to.
const pinPoolSize = 4

// pinRig is a multi-tenant API router served over HTTP on a small pool,
// with a plugin route that streams until its client leaves, one that reads
// once, and one that takes a write and touches no database.
type pinRig struct {
	srv    *httptest.Server
	pool   db.DB
	users  *db.UserStore
	hooks  *hooks.Registry
	secret string
	// writes counts the requests the write route's handler ran for, and
	// writesPinned those that found the request's tenant connection taken.
	writes, writesPinned atomic.Int64
}

func newPinRig(t *testing.T, pool db.DB, opts ...RouterOption) *pinRig {
	t.Helper()
	cfg := testConfig()
	cfg.DatabaseDriver = pool.Engine()
	cfg.MultiTenant = true

	stream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": open\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	read := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		row, err := pool.QueryRow(r.Context(), `SELECT COUNT(*) FROM sys_users WHERE tenant_id = $1`, core.TenantIDFromCtx(r.Context()))
		var n int
		if err == nil {
			err = row.Scan(&n)
		}
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	rig := &pinRig{pool: pool, users: db.NewUserStore(pool), secret: cfg.JWTSecret}
	write := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.writes.Add(1)
		if lc := db.LazyTenantConnFromCtx(r.Context()); lc != nil && lc.Acquired() != nil {
			rig.writesPinned.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	})
	reg := hooks.NewRegistry()
	router, err := NewAPIRouter(pool, cfg, reg, append([]RouterOption{WithLifetime(testLifetime(t)),
		WithPluginRoutes([]plugin.PluginRoutes{{
			Name: "pin-probe",
			Routes: []plugin.RouteDecl{
				{Method: http.MethodGet, Pattern: "/api/v1/pin-probe/stream", Group: plugin.GroupAuth, Handler: stream},
				{Method: http.MethodGet, Pattern: "/api/v1/pin-probe/read", Group: plugin.GroupAuth, Handler: read},
				{Method: http.MethodPost, Pattern: "/api/v1/pin-probe/write", Group: plugin.GroupAuth, Handler: write},
			},
		}})}, opts...)...)
	require.NoError(t, err)
	rig.srv = httptest.NewServer(router)
	t.Cleanup(rig.srv.Close)
	rig.hooks = reg
	return rig
}

// session creates a super admin in tenant and returns the user and a session
// token for them.
func (p *pinRig) session(t *testing.T, tenant string) (uuid.UUID, string) {
	t.Helper()
	return p.sessionAs(t, tenant, "super_admin")
}

// sessionAs is session for a user holding role.
func (p *pinRig) sessionAs(t *testing.T, tenant, role string) (uuid.UUID, string) {
	t.Helper()
	ctx := context.Background()
	u, err := p.users.Create(ctx, uuid.NewString()+"@pin.test", "!hash!", []string{role}, tenant)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.users.Delete(ctx, u.ID) })
	tok, err := auth.Sign(p.secret, 3600, u.ID, u.Email, u.Roles, tenant, u.TokenVersion, time.Time{})
	require.NoError(t, err)
	return u.ID, tok
}

// get sends a GET with tok and returns the response, which the caller closes.
func (p *pinRig) get(ctx context.Context, t *testing.T, path, tok string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.srv.URL+path, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := p.srv.Client().Do(req)
	require.NoError(t, err)
	return res
}

// open starts a stream and returns its lines as they arrive, after the
// first one has.
func (p *pinRig) open(t *testing.T, path, tok string) <-chan string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	res := p.get(ctx, t, path, tok)
	t.Cleanup(func() { _ = res.Body.Close() })
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("the stream was refused at the open: %d %s", res.StatusCode, body)
	}
	lines := make(chan string, 64)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			if sc.Text() != "" {
				lines <- sc.Text()
			}
		}
	}()
	select {
	case <-lines:
	case <-time.After(10 * time.Second):
		t.Fatal("the stream never sent its first line")
	}
	return lines
}

// requirePoolFree waits for every pool connection the streams might hold to
// come back.
func (p *pinRig) requirePoolFree(t *testing.T, what string) {
	t.Helper()
	assert.Eventually(t, func() bool { return p.pool.Stats().InUse == 0 }, 3*time.Second, 20*time.Millisecond,
		"%s: %d of %d pool connections still in use", what, p.pool.Stats().InUse, pinPoolSize)
}

// requireOtherTenantServed reads once with tok, a session in a tenant with no
// stream open, inside a deadline a request starved of a connection runs into.
func (p *pinRig) requireOtherTenantServed(t *testing.T, tok string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.srv.URL+"/api/v1/pin-probe/read", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := p.srv.Client().Do(req)
	require.NoError(t, err, "a read in a tenant with no stream open did not finish inside its deadline")
	defer res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
}

// bumpWithin ends the user's sessions inside a deadline, which a pool the
// streams hold would otherwise make wait forever.
func bumpWithin(p *pinRig, id uuid.UUID) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return p.users.BumpTokenVersion(ctx, id)
}

// pinDialects runs fn on each dialect the run covers, on a pool of
// pinPoolSize connections.
func pinDialects(t *testing.T, fn func(t *testing.T, pool db.DB)) {
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	for _, d := range []struct {
		name string
		pool func(*testing.T, int) db.DB
	}{
		{"postgres", testdb.PostgresWithMaxConns},
		{"mysql", testdb.MySQLWithMaxConns},
		{"mssql", testdb.MSSQLWithMaxConns},
	} {
		t.Run(d.name, func(t *testing.T) {
			if !testdb.ShouldTest(d.name) {
				t.Skipf("CI_DIALECT != %s", d.name)
			}
			fn(t, d.pool(t, pinPoolSize))
		})
	}
}

// An authenticated route that streams, as a plugin's event stream or socket
// does, kept the connection the session check took for its request until the
// client went away. Four idle streams in four tenants then held the whole
// pool, and a fifth tenant's read waited until its deadline. A stream that
// reads nothing holds nothing, and the session check still ends a session
// that was revoked.
func TestAPIRouter_SessionStreamHoldsNoPoolConnection(t *testing.T) {
	pinDialects(t, func(t *testing.T, pool db.DB) {
		rig := newPinRig(t, pool)
		_, other := rig.session(t, "pin_e")
		var firstUser uuid.UUID
		var firstToken string
		for i, tenant := range []string{"pin_a", "pin_b", "pin_c", "pin_d"} {
			id, tok := rig.session(t, tenant)
			if i == 0 {
				firstUser, firstToken = id, tok
			}
			rig.open(t, "/api/v1/pin-probe/stream", tok)
		}
		rig.requirePoolFree(t, "four idle session streams")
		rig.requireOtherTenantServed(t, other)

		require.NoError(t, bumpWithin(rig, firstUser))
		res := rig.get(context.Background(), t, "/api/v1/pin-probe/stream", firstToken)
		defer res.Body.Close()
		assert.Equal(t, http.StatusUnauthorized, res.StatusCode, "a stream opened with a revoked session")
	})
}

// The content change stream asks again before each change whether the
// caller's credential and grants still admit it. Those reads ran on the
// connection the request was scoped to, so a stream that had delivered one
// change kept that connection until its client went away. A stream holds no
// connection between changes, and a session revoked while it is open still
// ends it at the next change.
func TestContentStream_HoldsNoPoolConnectionBetweenChanges(t *testing.T) {
	pinDialects(t, func(t *testing.T, pool db.DB) {
		rig := newPinRig(t, pool)
		_, other := rig.session(t, "pin_e")
		tenants := []string{"pin_a", "pin_b", "pin_c", "pin_d"}
		streams := make([]<-chan string, len(tenants))
		var firstUser uuid.UUID
		for i, tenant := range tenants {
			id, tok := rig.session(t, tenant)
			if i == 0 {
				firstUser = id
			}
			streams[i] = rig.open(t, "/api/v1/content/notes/stream", tok)
		}
		rig.requirePoolFree(t, "four change streams before any change")
		change := func(tenant, title string) {
			require.NoError(t, rig.hooks.Run(core.WithTenantID(context.Background(), tenant),
				hooks.Event{Type: hooks.AfterUpdate, Schema: "notes", Data: map[string]any{"title": title}}))
		}
		next := func(i int) string {
			for {
				select {
				case line, ok := <-streams[i]:
					if !ok {
						t.Fatalf("stream %d ended", i)
					}
					if !strings.HasPrefix(line, ":") {
						return line
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("stream %d sent nothing for the change", i)
				}
			}
		}
		for i, tenant := range tenants {
			change(tenant, "first")
			assert.Contains(t, next(i), "first")
		}
		rig.requirePoolFree(t, "four change streams between changes")
		rig.requireOtherTenantServed(t, other)

		require.NoError(t, bumpWithin(rig, firstUser))
		change(tenants[0], "after the sign-out")
		assert.Equal(t, "event: error", next(0), "a stream whose session was revoked")
	})
}

// ruleTableChecker answers from rules kept in sys_permissions in the test's
// own database, read on the caller's context for every question, as the rule
// plugin does on a cache miss. pinned counts the questions asked on a context
// that carried the request's tenant connection.
type ruleTableChecker struct {
	pool   db.DB
	pinned atomic.Int64
}

func (c *ruleTableChecker) PermissionChecker() core.PermissionChecker { return c }

func (c *ruleTableChecker) Allowed(ctx context.Context, roles []string, resource, action string) (bool, error) {
	if db.LazyTenantConnFromCtx(ctx) != nil {
		c.pinned.Add(1)
	}
	for _, role := range roles {
		rows, err := c.pool.Query(ctx, `SELECT actions FROM sys_permissions WHERE role = $1 AND schema_name = $2 AND tenant_id IN ($3, '')`,
			role, resource, core.TenantIDFromCtx(ctx))
		if err != nil {
			return false, err
		}
		var granted []string
		for rows.Next() {
			var actions string
			if err := rows.Scan(&actions); err != nil {
				_ = rows.Close()
				return false, err
			}
			granted = append(granted, strings.Split(actions, ",")...)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return false, err
		}
		if err := rows.Close(); err != nil {
			return false, err
		}
		if slices.Contains(granted, action) {
			return true, nil
		}
	}
	return false, nil
}

// An editor reads a content type through a rule, not a super admin's pass.
// The stream asks the rule again before each change, on a connection it
// borrows for the read, so it holds none between changes. Withdrawing the
// rule while the stream is open ends it at the next change.
func TestContentStream_EndsWhenItsReadRuleIsWithdrawn(t *testing.T) {
	pinDialects(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		_, err := pool.Exec(ctx, `CREATE TABLE sys_permissions (role VARCHAR(100) NOT NULL, schema_name VARCHAR(255) NOT NULL, actions VARCHAR(255) NOT NULL, tenant_id VARCHAR(64) NOT NULL)`)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO sys_permissions (role, schema_name, actions, tenant_id) VALUES ($1, $2, $3, $4)`, "editor", "notes", "read", "")
		require.NoError(t, err)

		rules := &ruleTableChecker{pool: pool}
		rig := newPinRig(t, pool, WithPermissionChecker(rules), WithSchemaSource(newFakeSchemaSource(&core.Schema{Name: "notes"})))
		_, tok := rig.sessionAs(t, "pin_a", "editor")
		stream := rig.open(t, "/api/v1/content/notes/stream", tok)
		change := func(title string) {
			require.NoError(t, rig.hooks.Run(core.WithTenantID(ctx, "pin_a"), hooks.Event{Type: hooks.AfterUpdate, Schema: "notes",
				Data: map[string]any{"title": title, core.ContentStatusKey: core.ContentStatusPublished}}))
		}
		next := func() string {
			for {
				select {
				case line, ok := <-stream:
					require.True(t, ok, "the stream ended without saying why")
					if !strings.HasPrefix(line, ":") {
						return line
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the stream sent nothing for the change")
				}
			}
		}

		change("while the rule stands")
		assert.Contains(t, next(), "while the rule stands")
		rig.requirePoolFree(t, "a change stream between changes")

		withdraw, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_, err = pool.Exec(withdraw, `DELETE FROM sys_permissions WHERE role = $1 AND schema_name = $2`, "editor", "notes")
		require.NoError(t, err)
		change("after the rule was withdrawn")
		assert.Equal(t, "event: error", next())
		assert.Equal(t, `data: {"error":"permission denied"}`, next())
		assert.Zero(t, rules.pinned.Load(), "the stream asked the rule on the request's tenant connection")
	})
}

// archivedTable answers the archived check from a table in the test's own
// database, read on the context the middleware hands it, as the tenant
// registry does.
func archivedTable(pool db.DB) core.TenantArchivedFunc {
	return func(ctx context.Context, slug string) (bool, bool) {
		row, err := pool.QueryRow(ctx, `SELECT archived FROM archived_probe WHERE slug = $1`, slug)
		if err != nil {
			return false, false
		}
		var archived int
		if err := row.Scan(&archived); err != nil {
			return false, false
		}
		return archived == 1, true
	}
}

// post sends a POST with tok and returns the status.
func (p *pinRig) post(t *testing.T, path, tok string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.srv.URL+path, strings.NewReader(`{}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	res, err := p.srv.Client().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	return res.StatusCode
}

// The archived check runs before the handler of every write with a tenant,
// and it read on the request's context, so it took the request's tenant
// connection. A plugin route that streams a long answer to a POST then held
// that connection to the end, and one that read on a fresh context waited for
// a second. The check now borrows a connection for its read, so a handler
// that touches no database finds none taken, and a write to an archived
// tenant is still refused with 423 before the handler runs.
func TestAPIRouter_ArchivedCheckTakesNoTenantConnection(t *testing.T) {
	pinDialects(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		_, err := pool.Exec(ctx, `CREATE TABLE archived_probe (slug VARCHAR(64) NOT NULL, archived INT NOT NULL)`)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO archived_probe (slug, archived) VALUES ($1, 0), ($2, 1)`, "pin_live", "pin_gone")
		require.NoError(t, err)

		rig := newPinRig(t, pool, WithArchivedChecker(archivedTable(pool)))
		_, live := rig.session(t, "pin_live")
		_, gone := rig.session(t, "pin_gone")

		require.Equal(t, http.StatusOK, rig.post(t, "/api/v1/pin-probe/write", live))
		require.Equal(t, int64(1), rig.writes.Load(), "the write route's handler did not run")
		assert.Zero(t, rig.writesPinned.Load(), "the write's handler found the request's tenant connection already taken")
		rig.requirePoolFree(t, "a write that touched no database")

		assert.Equal(t, http.StatusLocked, rig.post(t, "/api/v1/pin-probe/write", gone), "a write to an archived tenant")
		assert.Equal(t, int64(1), rig.writes.Load(), "the handler ran for a write to an archived tenant")
	})
}

// The session checks of requests that wait on a full pool wait together: they
// need the connections of maxVersionReads reads between them, where each check
// used to queue for one of its own and its handler then queued again.
func TestAPIRouter_WaitingSessionChecksShareTheirConnections(t *testing.T) {
	pinDialects(t, func(t *testing.T, pool db.DB) {
		rig := newPinRig(t, pool)
		const requests = 12
		var tokens []string
		for i := range requests {
			_, tok := rig.session(t, fmt.Sprintf("pin_%c", 'a'+i))
			tokens = append(tokens, tok)
		}
		var held []*sql.Conn
		for range pinPoolSize {
			conn, err := pool.SQLDB().Conn(context.Background())
			require.NoError(t, err)
			held = append(held, conn)
		}
		free := sync.OnceFunc(func() {
			for _, conn := range held {
				_ = conn.Close()
			}
		})
		defer free()

		before := pool.Stats().WaitCount
		status := make(chan int, requests)
		for _, tok := range tokens {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, rig.srv.URL+"/api/v1/pin-probe/read", nil)
				req.Header.Set("Authorization", "Bearer "+tok)
				res, err := rig.srv.Client().Do(req)
				if err != nil {
					status <- 0
					return
				}
				_ = res.Body.Close()
				status <- res.StatusCode
			}()
		}
		// Every check that queues by itself would be waiting well within this.
		assert.Never(t, func() bool { return pool.Stats().WaitCount-before > maxVersionReads }, time.Second, 5*time.Millisecond,
			"the session checks queued for a connection each")
		assert.Equal(t, int64(maxVersionReads), pool.Stats().WaitCount-before)
		free()
		for range requests {
			assert.Equal(t, http.StatusOK, <-status)
		}
	})
}

// A pool that never frees a connection refuses every request once, at the bound
// each would have had alone, and the load shedder sees all of them queue while
// they wait. The route's own check does not queue a refused request again, so
// the answer comes well inside the listener's write timeout.
func TestAPIRouter_AHeldPoolRefusesEverySessionCheckAtItsBound(t *testing.T) {
	pinDialects(t, func(t *testing.T, pool db.DB) {
		rig := newPinRig(t, pool)
		const requests = 20
		var tokens []string
		for i := range requests {
			_, tok := rig.session(t, fmt.Sprintf("pin_%c", 'a'+i))
			tokens = append(tokens, tok)
		}
		var held []*sql.Conn
		for range pinPoolSize {
			conn, err := pool.SQLDB().Conn(context.Background())
			require.NoError(t, err)
			held = append(held, conn)
		}
		defer func() {
			for _, conn := range held {
				_ = conn.Close()
			}
		}()

		refused := db.AcquireRefusals()
		start := time.Now()
		type busyAnswer struct {
			status     int
			retryAfter string
			body       string
		}
		answers := make(chan busyAnswer, requests)
		for _, tok := range tokens {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, rig.srv.URL+"/api/v1/pin-probe/read", nil)
				req.Header.Set("Authorization", "Bearer "+tok)
				res, err := rig.srv.Client().Do(req)
				if err != nil {
					answers <- busyAnswer{body: err.Error()}
					return
				}
				defer res.Body.Close()
				body, _ := io.ReadAll(res.Body)
				answers <- busyAnswer{res.StatusCode, res.Header.Get("Retry-After"), string(body)}
			}()
		}
		assert.Eventually(t, func() bool { return db.TakeAcquireWaits().Waiting == requests }, db.AcquireWaitLimit, 10*time.Millisecond,
			"the load shedder does not see every request that queues")
		for range requests {
			got := <-answers
			assert.Equal(t, http.StatusServiceUnavailable, got.status, got.body)
			assert.NotEmpty(t, got.retryAfter)
			assert.Contains(t, got.body, "DATABASE_BUSY")
		}
		assert.Less(t, time.Since(start), db.AcquireWaitLimit+2*time.Second)
		assert.Equal(t, int64(requests), db.AcquireRefusals()-refused)
	})
}

// An open write on one account's row holds up that account's own checks on SQL
// Server without row versions, and nobody else's. With them on no check waits,
// not even for a write that holds the whole table, as a large purge can.
func TestSessionVersions_ALockHoldsUpOnlyTheChecksThatNeedIt(t *testing.T) {
	pinDialects(t, func(t *testing.T, pool db.DB) {
		rig := newPinRig(t, pool)
		locked, _ := rig.session(t, "pin_a")
		free, _ := rig.session(t, "pin_b")
		update := `UPDATE sys_users SET token_version = token_version + 1 WHERE id = '` + locked.String() + `'`
		type lockCase struct {
			name, rowVersions, write string
			lockedWaits              bool
		}
		cases := []lockCase{{name: "row held", write: update}}
		if pool.Engine() == "mssql" {
			cases = []lockCase{
				{"row held without row versions", "OFF", update, true},
				{"row held with row versions", "ON", update, false},
				{"table held with row versions", "ON", strings.Replace(update, "sys_users", "sys_users WITH (TABLOCKX)", 1), false},
			}
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if tc.rowVersions != "" {
					_, err := pool.Exec(ctx, `ALTER DATABASE CURRENT SET READ_COMMITTED_SNAPSHOT `+tc.rowVersions+` WITH ROLLBACK IMMEDIATE`)
					require.NoError(t, err)
				}
				v := newSessionVersions(rig.users, pool)
				before, err := v.GetTokenVersion(ctx, locked)
				require.NoError(t, err)
				tx, err := pool.SQLDB().BeginTx(ctx, nil)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				_, err = tx.ExecContext(ctx, tc.write)
				require.NoError(t, err)

				var held []<-chan versionAnswer
				for range maxVersionReads {
					held = append(held, ask(ctx, v, locked))
				}
				if tc.lockedWaits {
					require.Eventually(t, func() bool { return pool.Stats().InUse == 1+maxVersionReads }, 10*time.Second, 5*time.Millisecond,
						"the checks of the held account do not wait for the write")
				}
				freeCtx, cancelFree := context.WithTimeout(ctx, 4*time.Second)
				defer cancelFree()
				_, err = v.GetTokenVersion(freeCtx, free)
				assert.NoError(t, err, "a check of another account waited for the held one")
				if tc.lockedWaits {
					require.NoError(t, tx.Rollback())
				}
				for _, answer := range held {
					assert.Equal(t, versionAnswer{version: before}, <-answer)
				}
			})
		}
	})
}

// A request that holds its tenant connection reads its session's version on it,
// and asks the pool for no second one.
func TestSessionVersions_ReadOnAConnectionTheRequestHolds(t *testing.T) {
	pinDialects(t, func(t *testing.T, pool db.DB) {
		rig := newPinRig(t, pool)
		id, _ := rig.session(t, "pin_a")
		lc := db.NewLazyTenantConn(pool.SQLDB(), keepScope{})
		defer lc.Release("")
		ctx, cancel := context.WithTimeout(db.WithLazyTenantConn(context.Background(), lc), 10*time.Second)
		defer cancel()
		_, err := lc.Acquire(ctx)
		require.NoError(t, err)
		for range pinPoolSize - 1 {
			conn, err := pool.SQLDB().Conn(ctx)
			require.NoError(t, err)
			defer conn.Close()
		}
		_, err = newSessionVersions(rig.users, pool).GetTokenVersion(ctx, id)
		assert.NoError(t, err)
	})
}
