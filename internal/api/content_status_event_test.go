package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// Publishing or withdrawing an entry changes what a reader sees, so a
// subscriber that keeps a copy (a search index, a response cache, a webhook)
// has to hear about it the way it hears about any other update.
func TestContentHandler_StatusChangeFiresAfterUpdate(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"drafts"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "drafts", map[string]any{"title": "First"}))

		var mu sync.Mutex
		var seen []hooks.Event
		fx.content.hooks.Register("drafts", hooks.AfterUpdate, func(_ context.Context, e hooks.Event) error {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, e)
			return nil
		})

		for _, step := range []struct {
			path    string
			handler func(http.ResponseWriter, *http.Request)
		}{
			{"publish", fx.content.Publish},
			{"unpublish", fx.content.Unpublish},
		} {
			r := httptest.NewRequest(http.MethodPut, "/api/v1/content/drafts/"+id+"/"+step.path, nil)
			r = chiCtx(r.WithContext(fx.ctx), map[string]string{"schema": "drafts", "id": id})
			rr := httptest.NewRecorder()
			step.handler(rr, r)
			require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		}

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, seen, 2, "publish and unpublish each fire one after-update event")
		for _, e := range seen {
			assert.Equal(t, "drafts", e.Schema)
		}
	})
}

// setStatusVia sends one status change of an entry of drafts through h.
func (fx schemaContentFixture) setStatusVia(h *ContentHandler, id, status string) int {
	step := h.Publish
	if status == core.ContentStatusDraft {
		step = h.Unpublish
	}
	r := httptest.NewRequest(http.MethodPut, "/api/v1/content/drafts/"+id, nil)
	r = chiCtx(r.WithContext(fx.ctx), map[string]string{"schema": "drafts", "id": id})
	rr := httptest.NewRecorder()
	step(rr, r)
	return rr.Code
}

// A second replica can hold the entry in its cache from before the first one
// withdrew it and gave it another title. The event of its publish still names
// the entry as it was, the title included.
func TestContentHandler_StatusEventReadsTheRowBeforePastTheCache(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"drafts"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "drafts", map[string]any{"title": "First"}))
		other := *fx.content
		other.store = newTestContentStore(fx.pool, fx.content.schemas)
		other.hooks = hooks.NewRegistry()
		var seen []hooks.Event
		other.hooks.Register("drafts", hooks.AfterUpdate, func(_ context.Context, e hooks.Event) error {
			seen = append(seen, e)
			return nil
		})

		require.Equal(t, http.StatusNoContent, fx.setStatusVia(fx.content, id, core.ContentStatusPublished))
		r := httptest.NewRequest(http.MethodGet, "/api/v1/content/drafts/"+id, nil)
		rr := httptest.NewRecorder()
		other.Get(rr, chiCtx(r.WithContext(fx.ctx), map[string]string{"schema": "drafts", "id": id}))
		require.Equal(t, core.ContentStatusPublished, dataOf(t, rr)[core.ContentStatusKey])
		require.Equal(t, http.StatusNoContent, fx.setStatusVia(fx.content, id, core.ContentStatusDraft))
		require.Equal(t, http.StatusOK, fx.put(t, fx.content, "drafts", id, map[string]any{"title": "Second"}).Code)

		require.Equal(t, http.StatusNoContent, fx.setStatusVia(&other, id, core.ContentStatusPublished))
		require.Len(t, seen, 1)
		assert.Equal(t, core.ContentStatusDraft, seen[0].OldData[core.ContentStatusKey])
		assert.Equal(t, "Second", seen[0].OldData["title"])
		assert.Equal(t, core.ContentStatusPublished, seen[0].Data[core.ContentStatusKey])
	})
}

// Every status a call writes is replaced by exactly one later call, except
// the last. So over calls that run at once, the statuses the events name as
// replaced are the first status and all the written ones but the final one.
func TestContentHandler_StatusEventsAtOnceNameEachReplacedStatusOnce(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"drafts"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "drafts", map[string]any{"title": "First", core.ContentStatusKey: core.ContentStatusArchived}))
		var mu sync.Mutex
		replaced := map[any]int{}
		fx.content.hooks.Register("drafts", hooks.AfterUpdate, func(_ context.Context, e hooks.Event) error {
			mu.Lock()
			defer mu.Unlock()
			replaced[e.OldData[core.ContentStatusKey]]++
			return nil
		})

		const each = 20
		var wg sync.WaitGroup
		for _, status := range []string{core.ContentStatusPublished, core.ContentStatusDraft} {
			for range 2 {
				wg.Go(func() {
					for range each {
						assert.Equal(t, http.StatusNoContent, fx.setStatusVia(fx.content, id, status))
					}
				})
			}
		}
		wg.Wait()

		want := map[any]int{core.ContentStatusArchived: 1, core.ContentStatusPublished: 2 * each, core.ContentStatusDraft: 2 * each}
		want[dataOf(t, fx.get(t, "drafts", id))[core.ContentStatusKey]]--
		assert.Equal(t, want, replaced)
	})
}
