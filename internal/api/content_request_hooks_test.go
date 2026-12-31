package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/hooks"
)

// before_request fires at the start of every content handler, so a subscriber
// that refuses it refuses a status change, a restore and a relation write as
// it refuses an update, and nothing is stored.
func TestContentHandler_EveryRoute_AsksBeforeRequest(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"essays"}, func(t *testing.T, fx schemaContentFixture) {
		topic := fx.createStatus(t, "topics", "published", map[string]any{"name": "Go"})
		draft := fx.createStatus(t, "essays", "draft", map[string]any{"title": "first"})
		live := fx.createStatus(t, "essays", "published", map[string]any{"title": "first"})
		revs := &memRevisions{}
		fx.content.revisions = &revisionProvider{s: revs}
		require.Equal(t, http.StatusOK, fx.update(t, "essays", draft, map[string]any{"title": "second"}).Code)
		require.Len(t, revs.rows, 1)
		rev := revs.rows[0].ID.String()

		var asked []string
		h := *fx.content
		h.hooks = hooks.NewRegistry()
		h.hooks.Register("essays", hooks.BeforeRequest, func(_ context.Context, e hooks.Event) error {
			asked = append(asked, e.Method)
			return errors.New("refused")
		})
		for _, tc := range []struct {
			name, method, id, rest, asks string
			body                         any
			serve                        http.HandlerFunc
		}{
			{"publish", http.MethodPut, draft, "/publish", "update", nil, h.Publish},
			{"unpublish", http.MethodPut, live, "/unpublish", "update", nil, h.Unpublish},
			{"restore", http.MethodPut, draft, "/revisions/" + rev + "/restore", "update", nil, h.RestoreRevision},
			{"set relations", http.MethodPut, draft, "/relations/topics", "update", map[string]any{"ids": []string{topic}}, h.SetRelations},
			{"list revisions", http.MethodGet, draft, "/revisions", "list", nil, h.ListRevisions},
			{"list relations", http.MethodGet, draft, "/relations/topics", "list", nil, h.ListRelations},
		} {
			asked = nil
			rr := fx.send(t, fx.ctx, tc.method, "/api/v1/content/essays/"+tc.id+tc.rest,
				map[string]string{"schema": "essays", "id": tc.id, "rev_id": rev, "field": "topics"}, tc.body, tc.serve)
			assert.Equal(t, http.StatusForbidden, rr.Code, "%s: %s", tc.name, rr.Body.String())
			assert.Equal(t, []string{tc.asks}, asked, tc.name)
		}

		got := dataOf(t, fx.get(t, "essays", draft))
		assert.Equal(t, "draft", got["_status"], "a refused publish published")
		assert.Equal(t, "second", got["title"], "a refused restore restored")
		assert.Equal(t, "published", dataOf(t, fx.get(t, "essays", live))["_status"], "a refused unpublish unpublished")
		assert.Empty(t, fx.linked(t, "essays", draft, "topics"), "a refused relation write linked the topic")
	})
}

// after_response runs on every entry an answer carries, so a field a
// subscriber removes is in none of them: not in an earlier revision, not in a
// related entry and not in an entry a bulk create answers with.
func TestContentHandler_EveryAnswer_RunsAfterResponse(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"essays"}, func(t *testing.T, fx schemaContentFixture) {
		topic := fx.createStatus(t, "topics", "published", map[string]any{"name": "Go"})
		essay := fx.createStatus(t, "essays", "published", map[string]any{"title": "first"})
		params := map[string]string{"schema": "essays", "id": essay, "field": "topics"}
		base := "/api/v1/content/essays/" + essay
		require.Equal(t, http.StatusNoContent, fx.send(t, fx.ctx, http.MethodPut, base+"/relations/topics", params,
			map[string]any{"ids": []string{topic}}, fx.content.SetRelations).Code)
		fx.content.revisions = &revisionProvider{s: &memRevisions{}}
		require.Equal(t, http.StatusOK, fx.update(t, "essays", essay, map[string]any{"title": "second"}).Code)

		var ran []string
		h := *fx.content
		h.hooks = hooks.NewRegistry()
		remove := func(field string) func(context.Context, hooks.Event) error {
			return func(_ context.Context, e hooks.Event) error {
				ran = append(ran, e.Schema+" "+e.Method)
				delete(e.Data, field)
				return nil
			}
		}
		h.hooks.Register("essays", hooks.AfterResponse, remove("title"))
		h.hooks.Register("topics", hooks.AfterResponse, remove("name"))

		answered := func(rr *httptest.ResponseRecorder, into any) {
			t.Helper()
			require.Less(t, rr.Code, http.StatusMultipleChoices, rr.Body.String())
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), into), rr.Body.String())
		}
		type entry struct {
			Data map[string]any `json:"data"`
		}
		var revisions, created []entry
		var related struct {
			Data []entry `json:"data"`
		}
		answered(fx.send(t, fx.ctx, http.MethodGet, base+"/revisions", params, nil, h.ListRevisions), &revisions)
		answered(fx.send(t, fx.ctx, http.MethodGet, base+"/relations/topics", params, nil, h.ListRelations), &related)
		answered(fx.send(t, fx.ctx, http.MethodPost, "/api/v1/content/essays/bulk", params,
			map[string]any{"items": []any{map[string]any{"title": "third"}}}, h.BulkCreate), &created)

		assert.Equal(t, []string{"essays list", "topics list", "essays create"}, ran)
		for name, tc := range map[string]struct {
			rows  []entry
			field string
		}{"revisions": {revisions, "title"}, "related": {related.Data, "name"}, "created": {created, "title"}} {
			require.Len(t, tc.rows, 1, name)
			assert.NotEmpty(t, tc.rows[0].Data, name)
			assert.NotContains(t, tc.rows[0].Data, tc.field, name)
		}
	})
}

// A revision is masked before its subscribers run, as an entry of a list is,
// so a subscriber never sees a field the caller's rules hide.
func TestContentHandler_ListRevisions_MasksBeforeAfterResponse(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "notes", map[string]any{"title": "First", "body": "first"}))
		fx.content.revisions = &revisionProvider{s: &memRevisions{}}
		require.Equal(t, http.StatusOK, fx.update(t, "notes", id, map[string]any{"title": "Second"}).Code)

		var seen []map[string]any
		h := *fx.content
		h.perms = fakeProvider{schemaMask{"notes": {"body"}}}
		h.hooks = hooks.NewRegistry()
		h.hooks.Register("notes", hooks.AfterResponse, func(_ context.Context, e hooks.Event) error {
			seen = append(seen, e.Data)
			return nil
		})
		rr := fx.send(t, asEditor(fx.ctx), http.MethodGet, "/api/v1/content/notes/"+id+"/revisions",
			map[string]string{"schema": "notes", "id": id}, nil, h.ListRevisions)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		require.Len(t, seen, 1)
		assert.Equal(t, "First", seen[0]["title"])
		assert.NotContains(t, seen[0], "body", "the subscriber saw a hidden field")
	})
}
