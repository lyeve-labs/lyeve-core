package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	apimw "github.com/lyeve-labs/lyeve-core/internal/middleware"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// put saves data over the entry id through the content route.
func (fx schemaContentFixture) put(t *testing.T, h *ContentHandler, schema, id string, data map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"data": data})
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodPut, "/api/v1/content/"+schema+"/"+id, strings.NewReader(string(body)))
	r = chiCtx(r.WithContext(fx.ctx), map[string]string{"schema": schema, "id": id})
	rr := httptest.NewRecorder()
	h.Update(rr, r)
	return rr
}

// rivalSaves makes every save of the entry id through h race a rival save of
// the same entry for its first `losses` attempts. The rival is a whole second
// save through h, and it lands after the first save has read the entry and
// before it writes, which is the window two clients saving at once share. It
// counts the first save's attempts and records each rival's status.
func rivalSaves(t *testing.T, fx schemaContentFixture, h *ContentHandler, id string, losses int32) (attempts *atomic.Int32, rivals *[]int) {
	t.Helper()
	attempts = new(atomic.Int32)
	rivals = new([]int)
	h.hooks = hooks.NewRegistry()
	h.hooks.Register("fixtures", hooks.BeforeUpdate, func(_ context.Context, ev hooks.Event) error {
		if title, _ := ev.Data["title"].(string); strings.HasPrefix(title, "rival") {
			return nil
		}
		n := attempts.Add(1)
		if n > losses {
			return nil
		}
		rr := fx.put(t, h, "fixtures", id, map[string]any{"title": fmt.Sprintf("rival %d", n)})
		*rivals = append(*rivals, rr.Code)
		return nil
	})
	return attempts, rivals
}

// A save that sent no version and lost the race once reads the entry again
// and writes once more, so the later writer wins rather than answering an
// outage. A save that loses twice answers 409, after exactly one retry.
func TestContentHandler_Update_LostRace(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"fixtures"}, func(t *testing.T, fx schemaContentFixture) {
		t.Run("a save that loses once retries and wins", func(t *testing.T) {
			id := createdID(t, fx.create(t, "fixtures", map[string]any{"title": "first"}))
			attempts, rivals := rivalSaves(t, fx, fx.content, id, 1)

			rr := fx.put(t, fx.content, "fixtures", id, map[string]any{"title": "later"})
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.Equal(t, []int{http.StatusOK}, *rivals)
			assert.Equal(t, int32(2), attempts.Load(), "the save did not retry once")

			got := fx.get(t, "fixtures", id)
			require.Equal(t, http.StatusOK, got.Code, got.Body.String())
			assert.Equal(t, "later", dataOf(t, got)["title"], "the later writer did not win")
		})

		t.Run("a save that loses twice answers 409", func(t *testing.T) {
			id := createdID(t, fx.create(t, "fixtures", map[string]any{"title": "first"}))
			attempts, rivals := rivalSaves(t, fx, fx.content, id, 2)

			rr := fx.put(t, fx.content, "fixtures", id, map[string]any{"title": "later"})
			assert.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
			assert.Equal(t, []int{http.StatusOK, http.StatusOK}, *rivals)
			assert.Equal(t, int32(2), attempts.Load(), "the save retried other than once")

			got := fx.get(t, "fixtures", id)
			require.Equal(t, http.StatusOK, got.Code, got.Body.String())
			assert.Equal(t, "rival 2", dataOf(t, got)["title"])
		})
	})
}

// A restore is an update, so it loses the race the same way: once is retried
// and the restore wins, twice answers 409 after exactly one retry.
func TestContentHandler_RestoreRevision_LostRace(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"fixtures"}, func(t *testing.T, fx schemaContentFixture) {
		revs := &memRevisions{}
		h := *fx.content
		h.revisions = &revisionProvider{s: revs}

		// revisionOfFirst makes an entry titled first, saves over it, and
		// returns the entry and the revision that holds first.
		revisionOfFirst := func(t *testing.T) (id, revID string) {
			t.Helper()
			id = createdID(t, fx.create(t, "fixtures", map[string]any{"title": "first"}))
			require.Equal(t, http.StatusOK, fx.put(t, &h, "fixtures", id, map[string]any{"title": "second"}).Code)
			revs.mu.Lock()
			defer revs.mu.Unlock()
			for _, rev := range revs.rows {
				if rev.RecordID.String() == id && rev.Data["title"] == "first" {
					return id, rev.ID.String()
				}
			}
			t.Fatal("the save over first recorded no revision")
			return "", ""
		}

		// restoreEvents subscribes to after_update on h and keeps the events
		// that carry the restored title, leaving out the rivals' own saves.
		// It runs after rivalSaves, which replaces the registry.
		restoreEvents := func() *[]hooks.Event {
			seen := new([]hooks.Event)
			h.hooks.Register("fixtures", hooks.AfterUpdate, func(_ context.Context, ev hooks.Event) error {
				if ev.Data["title"] == "first" {
					*seen = append(*seen, ev)
				}
				return nil
			})
			return seen
		}

		t.Run("a restore that loses once retries and wins", func(t *testing.T) {
			id, revID := revisionOfFirst(t)
			attempts, rivals := rivalSaves(t, fx, &h, id, 1)
			seen := restoreEvents()

			rr := fx.restoreRevision(t, &h, "fixtures", id, revID)
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.Equal(t, []int{http.StatusOK}, *rivals)
			assert.Equal(t, int32(2), attempts.Load(), "the restore did not retry once")
			assert.Equal(t, "first", dataOf(t, fx.get(t, "fixtures", id))["title"], "the restore did not win")
			require.Len(t, *seen, 1, "the restore published no after_update event")
			assert.Equal(t, "rival 1", (*seen)[0].OldData["title"], "the event's before is not the entry the retry replaced")
		})

		t.Run("a restore that loses twice answers 409", func(t *testing.T) {
			id, revID := revisionOfFirst(t)
			attempts, rivals := rivalSaves(t, fx, &h, id, 2)
			seen := restoreEvents()

			rr := fx.restoreRevision(t, &h, "fixtures", id, revID)
			assert.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
			assert.Empty(t, *seen, "a restore that answered 409 published an after_update event")
			assert.Equal(t, []int{http.StatusOK, http.StatusOK}, *rivals)
			assert.Equal(t, int32(2), attempts.Load(), "the restore retried other than once")
			assert.Equal(t, "rival 2", dataOf(t, fx.get(t, "fixtures", id))["title"])
		})
	})
}

// refusingUpdates is a real pool whose UPDATE statements fail with err, and
// which counts them. Every other statement runs.
type refusingUpdates struct {
	db.DB
	err     error
	updates atomic.Int32
}

func (p *refusingUpdates) refuses(q string) bool {
	if !strings.HasPrefix(strings.TrimSpace(q), "UPDATE") {
		return false
	}
	p.updates.Add(1)
	return true
}

func (p *refusingUpdates) Exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	if p.refuses(q) {
		return nil, p.err
	}
	return p.DB.Exec(ctx, q, args...)
}

func (p *refusingUpdates) QueryRow(ctx context.Context, q string, args ...any) (*sql.Row, error) {
	if p.refuses(q) {
		return nil, p.err
	}
	return p.DB.QueryRow(ctx, q, args...)
}

// Only a lost race is retried and answered 409. An entry deleted under the
// save is a 404, a busy pool keeps its DATABASE_BUSY answer, and a failed
// statement keeps its 503. Neither of the last two is run again.
func TestContentHandler_Update_FailureKeepsItsStatus(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"fixtures"}, func(t *testing.T, fx schemaContentFixture) {
		t.Run("an entry deleted under the save is not found", func(t *testing.T) {
			id := createdID(t, fx.create(t, "fixtures", map[string]any{"title": "first"}))
			fx.content.hooks = hooks.NewRegistry()
			fx.content.hooks.Register("fixtures", hooks.BeforeUpdate, func(context.Context, hooks.Event) error {
				r := httptest.NewRequest(http.MethodDelete, "/api/v1/content/fixtures/"+id, nil)
				r = chiCtx(r.WithContext(fx.ctx), map[string]string{"schema": "fixtures", "id": id})
				rr := httptest.NewRecorder()
				fx.content.Delete(rr, r)
				require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
				return nil
			})

			rr := fx.put(t, fx.content, "fixtures", id, map[string]any{"title": "later"})
			assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		})

		t.Run("a busy pool answers DATABASE_BUSY without a retry", func(t *testing.T) {
			id := createdID(t, fx.create(t, "fixtures", map[string]any{"title": "first"}))
			fx.content.hooks = hooks.NewRegistry()

			// The pool holds one connection, and a BeforeUpdate hook takes it,
			// so the update waits out a real acquire bound and is refused.
			pool := fx.pool.SQLDB()
			before := pool.Stats().MaxOpenConnections
			pool.SetMaxOpenConns(1)
			t.Cleanup(func() { pool.SetMaxOpenConns(before) })
			var attempts atomic.Int32
			var held *sql.Conn
			fx.content.hooks.Register("fixtures", hooks.BeforeUpdate, func(context.Context, hooks.Event) error {
				attempts.Add(1)
				var err error
				held, err = pool.Conn(context.Background())
				return err
			})

			body, err := json.Marshal(map[string]any{"data": map[string]any{"title": "later"}})
			require.NoError(t, err)
			ctx, _ := engine.WithAcquireScope(fx.ctx, 200*time.Millisecond)
			r := httptest.NewRequest(http.MethodPut, "/api/v1/content/fixtures/"+id, strings.NewReader(string(body)))
			r = chiCtx(r.WithContext(ctx), map[string]string{"schema": "fixtures", "id": id})
			rr := httptest.NewRecorder()
			apimw.DatabaseBusy(http.HandlerFunc(fx.content.Update)).ServeHTTP(rr, r)
			require.NotNil(t, held, "the hook never took the connection")
			require.NoError(t, held.Close())

			assert.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body.String())
			assert.Equal(t, httpx.DatabaseRetryAfter, rr.Header().Get("Retry-After"))
			assert.Contains(t, rr.Body.String(), `"code":"DATABASE_BUSY"`)
			assert.Equal(t, int32(1), attempts.Load(), "a refused save was tried again")
		})

		t.Run("a driver failure answers 503 without a retry", func(t *testing.T) {
			id := createdID(t, fx.create(t, "fixtures", map[string]any{"title": "first"}))
			src := fx.eng.SchemaSource()
			pool := &refusingUpdates{DB: fx.pool, err: errors.New("driver: bad connection")}
			h := &ContentHandler{store: newTestContentStore(pool, src).WithValueShaper(fx.rules), schemas: src, rules: fx.rules, hooks: hooks.NewRegistry()}

			rr := fx.put(t, h, "fixtures", id, map[string]any{"title": "later"})
			assert.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body.String())
			assert.Equal(t, int32(1), pool.updates.Load(), "the failed statement was run again")
		})
	})
}
