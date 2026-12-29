package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	apimw "github.com/lyeve-labs/lyeve-core/internal/middleware"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/core/enginehost"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

// boundWriteTimeout is the write timeout of the listener the tests serve on.
// A write's work is ended at half of it, because the two seconds the bound
// keeps inside a longer timeout would leave one second here.
const boundWriteTimeout = 3 * time.Second

// pastTheWriteTimeout is when the cut test lets go of the key it holds, after
// the listener's write timeout has passed.
const pastTheWriteTimeout = boundWriteTimeout + time.Second

// pastTheAnswerMargin is how long a committed write works before it answers.
// It lies past the write deadline the request starts with, the bound plus
// five seconds, so only the deadline a commit restores lets the answer out.
const pastTheAnswerMargin = 7 * time.Second

// The table is named like an engine table so that it is found in the
// engine's own database from a connection scoped to a tenant.
const boundTable = "sys_write_bound_probe"

// boundRig is the API router with two plugin write routes, served over HTTP
// by a listener whose write timeout is boundWriteTimeout.
type boundRig struct {
	srv   *httptest.Server
	pool  db.DB
	token string
	// done receives once each time a write route's handler returns.
	done chan struct{}
}

func newBoundRig(t *testing.T, pool db.DB) *boundRig {
	t.Helper()
	ctx := context.Background()
	_, err := pool.Exec(ctx, `CREATE TABLE `+boundTable+` (id VARCHAR(64) NOT NULL PRIMARY KEY)`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DROP TABLE `+boundTable) })

	rig := &boundRig{pool: pool, done: make(chan struct{}, 4)}
	insert := func(ctx context.Context, id string) error {
		return db.WriteInTransaction(ctx, pool, func(ctx context.Context) error {
			_, err := pool.Exec(ctx, `INSERT INTO `+boundTable+` (id) VALUES ($1)`, id)
			return err
		})
	}
	// write stores one row and answers 201.
	write := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { rig.done <- struct{}{} }()
		if err := insert(r.Context(), r.URL.Query().Get("id")); err != nil {
			httpx.Error(w, httpx.StoreStatusFor(err), "write failed")
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	// writeThenWork stores one row and then works past the listener's write
	// timeout and the request's first write deadline before it reads the row
	// back and answers, as a write whose after-commit subscribers run in the
	// request does on a loaded host.
	writeThenWork := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { rig.done <- struct{}{} }()
		id := r.URL.Query().Get("id")
		if err := insert(r.Context(), id); err != nil {
			httpx.Error(w, httpx.StoreStatusFor(err), "write failed")
			return
		}
		time.Sleep(pastTheAnswerMargin)
		if n, err := rig.count(r.Context(), id); err != nil || n != 1 {
			httpx.Error(w, http.StatusServiceUnavailable, "read back failed")
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	cfg := testConfig()
	cfg.DatabaseDriver = pool.Engine()
	cfg.MultiTenant = true
	// engineConnWrite commits on a connection from the engine host, where
	// the engine cannot see the commit, and then works past the bound before
	// it reads the row back through the request, as a plugin that owns its
	// tables does.
	host := enginehost.NewHost(pool, pool.SQLDB(), cfg, hooks.NewRegistry(), "test")
	engineConnWrite := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { rig.done <- struct{}{} }()
		id := r.URL.Query().Get("id")
		if err := commitOnEngineConn(r.Context(), host.(core.EngineDBConnProvider), id); err != nil {
			httpx.Error(w, httpx.StoreStatusFor(err), "write failed")
			return
		}
		time.Sleep(2 * time.Second)
		if n, err := rig.count(r.Context(), id); err != nil || n != 1 {
			httpx.Error(w, http.StatusServiceUnavailable, "read back failed")
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	router, err := NewAPIRouter(pool, cfg, hooks.NewRegistry(), WithLifetime(testLifetime(t)),
		WithPluginRoutes([]plugin.PluginRoutes{{
			Name: "bound-probe",
			Routes: []plugin.RouteDecl{
				{Method: http.MethodPost, Pattern: "/api/v1/bound-probe/write", Group: plugin.GroupAuth, Handler: write},
				{Method: http.MethodPost, Pattern: "/api/v1/bound-probe/write-then-work", Group: plugin.GroupAuth, Handler: writeThenWork},
				{Method: http.MethodPost, Pattern: "/api/v1/bound-probe/engine-conn", Group: plugin.GroupAuth, Handler: engineConnWrite},
			},
		}}))
	require.NoError(t, err)
	rig.srv = httptest.NewUnstartedServer(router)
	rig.srv.Config.WriteTimeout = boundWriteTimeout
	rig.srv.Start()
	t.Cleanup(rig.srv.Close)

	users := db.NewUserStore(pool)
	u, err := users.Create(ctx, uuid.NewString()+"@bound.test", "!hash!", []string{"super_admin"}, "bound_a")
	require.NoError(t, err)
	t.Cleanup(func() { _ = users.Delete(ctx, u.ID) })
	rig.token, err = auth.Sign(cfg.JWTSecret, 3600, u.ID, u.Email, u.Roles, "bound_a", u.TokenVersion, time.Time{})
	require.NoError(t, err)
	return rig
}

// commitOnEngineConn inserts id in a transaction of its own on a connection
// the engine host hands out. The id is a generated UUID, so it is written
// into the statement rather than bound in each dialect's placeholder form.
func commitOnEngineConn(ctx context.Context, p core.EngineDBConnProvider, id string) error {
	conn, err := p.EngineDBConn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op once committed
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+boundTable+` (id) VALUES ('`+id+`')`); err != nil {
		return err
	}
	return tx.Commit()
}

func (b *boundRig) count(ctx context.Context, id string) (int, error) {
	row, err := b.pool.QueryRow(ctx, `SELECT COUNT(*) FROM `+boundTable+` WHERE id = $1`, id)
	if err != nil {
		return 0, err
	}
	var n int
	return n, row.Scan(&n)
}

// post sends a write and returns its response with the body read, or the
// error the client met.
func (b *boundRig) post(t *testing.T, path, id string) (*http.Response, []byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.srv.URL+path+"?id="+id, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+b.token)
	res, err := b.srv.Client().Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	return res, body, err
}

// waitHandler waits for the write route's handler to return, so nothing it
// does can land after the test reads the table.
func (b *boundRig) waitHandler(t *testing.T) {
	t.Helper()
	select {
	case <-b.done:
	case <-time.After(15 * time.Second):
		t.Fatal("the write handler never returned")
	}
}

// A write that commits and then answers after the listener's write timeout
// passed lost its answer: the listener cut the response, the client saw the
// connection drop, and a proxy in front answered 502 for a row that was
// stored. The commit lifts the write's bound, and its answer goes out.
func TestWriteBound_CommittedWriteAnswersPastTheWriteTimeout(t *testing.T) {
	pinDialects(t, func(t *testing.T, pool db.DB) {
		rig := newBoundRig(t, pool)
		id := uuid.NewString()
		res, body, err := rig.post(t, "/api/v1/bound-probe/write-then-work", id)
		rig.waitHandler(t)
		require.NoError(t, err, "the client got no answer for a write that committed")
		assert.Equal(t, http.StatusCreated, res.StatusCode, string(body))
		n, err := rig.count(context.Background(), id)
		require.NoError(t, err)
		assert.Equal(t, 1, n, "the row the answer reports")
	})
}

// A commit that starts inside the bound and ends after the listener's write
// timeout and the request's first write deadline is not canceled partway,
// and its answer goes out. A deferred trigger that sleeps makes the commit
// itself slow. Only Postgres defers a trigger to the commit.
func TestWriteBound_SlowCommitAnswersPastTheWriteTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	if !testdb.ShouldTest("postgres") {
		t.Skip("CI_DIALECT != postgres")
	}
	pool := testdb.PostgresWithMaxConns(t, pinPoolSize)
	rig := newBoundRig(t, pool)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `CREATE FUNCTION write_bound_slow_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_sleep(7); RETURN NULL; END $$`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `CREATE CONSTRAINT TRIGGER write_bound_slow_commit AFTER INSERT ON `+boundTable+`
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION write_bound_slow_commit()`)
	require.NoError(t, err)

	id := uuid.NewString()
	start := time.Now()
	res, body, err := rig.post(t, "/api/v1/bound-probe/write", id)
	rig.waitHandler(t)
	require.NoError(t, err, "the client got no answer for a write that committed")
	assert.Equal(t, http.StatusCreated, res.StatusCode, string(body))
	assert.Greater(t, time.Since(start), pastTheAnswerMargin, "the commit ended after the first write deadline")
	n, err := rig.count(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the row the answer reports")
}

// A plugin that commits on the engine's own connection commits where the
// engine cannot see it. Taking that connection lifts the bound, so work after
// the commit is not cut and answered as if nothing was stored.
func TestWriteBound_CommitOnTheEngineConnectionAnswersItsStatus(t *testing.T) {
	pinDialects(t, func(t *testing.T, pool db.DB) {
		rig := newBoundRig(t, pool)
		id := uuid.NewString()
		res, body, err := rig.post(t, "/api/v1/bound-probe/engine-conn", id)
		rig.waitHandler(t)
		require.NoError(t, err)
		assert.Equal(t, http.StatusCreated, res.StatusCode, "answered %s for a stored row", body)
		n, err := rig.count(context.Background(), id)
		require.NoError(t, err)
		assert.Equal(t, 1, n, "the row the answer reports")
	})
}

// A write still waiting inside its transaction when the bound passes is
// rolled back and answered 503 with Retry-After before the listener's write
// timeout, so the client learns that nothing was stored and may retry. The
// test holds the key the write inserts in a transaction of its own and lets
// it go only after the write timeout. Without the bound the write waited for
// it, committed then, and its answer was cut.
func TestWriteBound_WriteCutBeforeItsCommitStoresNothing(t *testing.T) {
	pinDialects(t, func(t *testing.T, pool db.DB) {
		rig := newBoundRig(t, pool)
		ctx := context.Background()
		id := uuid.NewString()
		hold, err := pool.Begin(ctx)
		require.NoError(t, err)
		_, err = hold.ExecContext(ctx, `INSERT INTO `+boundTable+` (id) VALUES ('`+id+`')`)
		require.NoError(t, err)
		released := make(chan struct{})
		time.AfterFunc(pastTheWriteTimeout, func() {
			_ = hold.Rollback()
			close(released)
		})

		start := time.Now()
		res, body, err := rig.post(t, "/api/v1/bound-probe/write", id)
		elapsed := time.Since(start)
		rig.waitHandler(t)
		<-released
		require.NoError(t, err, "the client got no answer")
		t.Logf("answered %d after %s", res.StatusCode, elapsed.Round(time.Millisecond))
		assert.Equal(t, http.StatusServiceUnavailable, res.StatusCode, string(body))
		assert.Equal(t, httpx.DatabaseRetryAfter, res.Header.Get("Retry-After"))
		var envelope struct {
			Code string `json:"code"`
		}
		require.NoError(t, json.Unmarshal(body, &envelope), string(body))
		assert.Equal(t, "DATABASE_BUSY", envelope.Code)
		assert.Less(t, elapsed, boundWriteTimeout, "answered before the listener's write timeout")
		n, err := rig.count(ctx, id)
		require.NoError(t, err)
		assert.Zero(t, n, "a write answered 503 stored its row")
	})
}

// The first write to a type in a process checks that its table has a tenant
// column, in a statement that commits on its own. That commit lifted the
// request's bound, so the first create waited for a held parent past the
// write timeout while every later one was refused in time. Both are now
// refused, and a retry stores its row once the parent is free.
func TestWriteBound_FirstRelationWriteOfAProcessIsCut(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	forEachDialectWithSchemas(t, []string{"counted"}, func(t *testing.T, fx schemaContentFixture) {
		ctx := context.Background()
		job := createdID(t, fx.create(t, "ct_jobs", map[string]any{"title": "parent"}))

		// A store of its own has checked no table yet, as after a start.
		src := fx.eng.SchemaSource()
		h := &ContentHandler{store: newTestContentStore(fx.pool, src).WithValueShaper(fx.rules), schemas: src, rules: fx.rules, hooks: hooks.NewRegistry()}
		srv := httptest.NewUnstartedServer(apimw.DatabaseBusy(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r = r.WithContext(asSuperAdmin(tenant.WithID(r.Context(), "t1")))
			h.Create(w, chiCtx(r, map[string]string{"schema": "ct_steps"}))
		})))
		srv.Config.WriteTimeout = boundWriteTimeout
		srv.Start()
		t.Cleanup(srv.Close)
		create := func(title string) (int, string, time.Duration) {
			body, err := json.Marshal(map[string]any{"data": map[string]any{"title": title, "job": job}})
			require.NoError(t, err)
			start := time.Now()
			res, err := srv.Client().Post(srv.URL, "application/json", bytes.NewReader(body))
			require.NoError(t, err, "the client got no answer")
			defer res.Body.Close()
			answer, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			return res.StatusCode, string(answer), time.Since(start)
		}

		for _, title := range []string{"first", "second"} {
			hold, err := fx.pool.Begin(ctx)
			require.NoError(t, err)
			_, err = hold.ExecContext(ctx, `UPDATE `+domain.TableName("ct_jobs")+` SET title = 'held' WHERE id = '`+job+`'`)
			require.NoError(t, err)
			released := make(chan struct{})
			time.AfterFunc(pastTheWriteTimeout, func() {
				_ = hold.Rollback()
				close(released)
			})
			status, body, elapsed := create(title)
			<-released
			t.Logf("the %s create answered %d after %s", title, status, elapsed.Round(time.Millisecond))
			assert.Equal(t, http.StatusServiceUnavailable, status, "%s: %s", title, body)
			assert.Contains(t, body, `"code":"DATABASE_BUSY"`, title)
			assert.Less(t, elapsed, boundWriteTimeout, "%s: answered before the listener's write timeout", title)
			assert.Zero(t, fx.rowCount(t, "ct_steps"), "%s: a write answered 503 stored its row", title)
		}

		status, body, _ := create("retry")
		assert.Equal(t, http.StatusCreated, status, body)
		assert.Equal(t, 1, fx.rowCount(t, "ct_steps"))
	})
}
