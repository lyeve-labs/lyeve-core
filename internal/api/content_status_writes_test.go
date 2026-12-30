package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// oneRevision accepts snapshots and serves one stored revision for any id. A
// restore writes a revision only into the record it was taken from, so the
// stored revision names the record the test restores.
type oneRevision struct {
	core.RecordRevisionStore
	rev core.RecordRevision
}

func (oneRevision) SaveRecordRevision(context.Context, string, uuid.UUID, map[string]any, *uuid.UUID) error {
	return nil
}

func (o oneRevision) GetRecordRevision(context.Context, uuid.UUID) (core.RecordRevision, error) {
	return o.rev, nil
}

// An update and a restore change fields, never the publication status. A
// client writes back the body it read with its status in it, and restoring a
// revision taken while the row was published would otherwise publish a draft.
// The publish route still publishes.
func TestContentHandler_UpdateAndRestoreKeepTheStatus(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"drafts"}, func(t *testing.T, fx schemaContentFixture) {
		fx.content.perms = fakeProvider{editorChecker{}}
		id := fx.createStatus(t, "drafts", "draft", map[string]any{"title": "unreleased"})
		one := map[string]string{"schema": "drafts", "id": id}
		readerStatus := func() int {
			t.Helper()
			return fx.send(t, asReader(fx.ctx), http.MethodGet, "/api/v1/content/drafts/"+id, one, nil, fx.content.Get).Code
		}

		rr := fx.send(t, asEditor(fx.ctx), http.MethodPut, "/api/v1/content/drafts/"+id, one,
			map[string]any{"data": map[string]any{"title": "revised", "_status": "draft"}}, fx.content.Update)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, "revised", dataOf(t, rr)["title"])
		assert.Equal(t, "draft", dataOf(t, rr)["_status"], "an update published the row")
		assert.Equal(t, http.StatusNotFound, readerStatus(), "a reader read the draft after an update")

		fx.content.revisions = fakeRevisionProvider{oneRevision{rev: core.RecordRevision{
			ID: uuid.New(), SchemaName: "drafts", RecordID: uuid.MustParse(id),
			Data: map[string]any{"title": "as published", "_status": "published"},
		}}}
		revID := uuid.NewString()
		rr = fx.send(t, asEditor(fx.ctx), http.MethodPut, "/api/v1/content/drafts/"+id+"/revisions/"+revID+"/restore",
			map[string]string{"schema": "drafts", "id": id, "rev_id": revID}, nil, fx.content.RestoreRevision)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, "as published", dataOf(t, rr)["title"])
		assert.Equal(t, "draft", dataOf(t, rr)["_status"], "a restore published the row")
		assert.Equal(t, http.StatusNotFound, readerStatus(), "a reader read the draft after a restore")

		rr = fx.send(t, asEditor(fx.ctx), http.MethodPut, "/api/v1/content/drafts/"+id+"/publish", one, nil, fx.content.Publish)
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Equal(t, http.StatusOK, readerStatus(), "the publish route did not publish")
	})
}

// An update that asks for another status is refused and stores nothing, so the
// caller learns that the publish and unpublish routes change it. A null status
// is another status too, because a row with none reads as published.
func TestContentHandler_Update_RefusesAnotherStatus(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"drafts", "notes"}, func(t *testing.T, fx schemaContentFixture) {
		id := fx.createStatus(t, "drafts", "draft", map[string]any{"title": "first"})
		for _, status := range []any{"published", "archived", "", nil, map[string]any{}} {
			rr := fx.update(t, "drafts", id, map[string]any{"title": "second", "_status": status})
			require.Equal(t, http.StatusUnprocessableEntity, rr.Code, "%v: %s", status, rr.Body.String())
			assert.Contains(t, rr.Body.String(), "VALIDATION_STATUS_NOT_UPDATABLE", "%v", status)
			assert.Contains(t, rr.Body.String(), "/publish or /unpublish", "%v", status)
		}
		got := dataOf(t, fx.get(t, "drafts", id))
		assert.Equal(t, "first", got["title"], "a refused update stored its fields")
		assert.Equal(t, "draft", got["_status"])

		// A type with no draft and publish keeps no status, so the key is one
		// it does not know, as on a create.
		note := createdID(t, fx.create(t, "notes", map[string]any{"title": "First", "body": "first"}))
		rr := fx.update(t, "notes", note, map[string]any{"body": "second", "_status": "draft"})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	})
}

// The status is compared with the one in the database. Another replica can
// have published the entry since this one cached it, and the client that read
// it there sends back the status it has now.
func TestContentHandler_Update_ComparesTheStatusPastTheCache(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"drafts"}, func(t *testing.T, fx schemaContentFixture) {
		id := fx.createStatus(t, "drafts", "draft", map[string]any{"title": "first"})
		require.Equal(t, "draft", dataOf(t, fx.get(t, "drafts", id))["_status"], "the entry is in the item cache")
		replica := newTestContentStore(fx.pool, fx.content.schemas)
		_, err := replica.SetStatus(fx.ctx, "drafts", uuid.MustParse(id), "published")
		require.NoError(t, err)

		rr := fx.update(t, "drafts", id, map[string]any{"title": "second", "_status": "published"})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, "second", dataOf(t, rr)["title"])
		assert.Equal(t, "published", dataOf(t, rr)["_status"])
	})
}

// An editor who unpublishes the entry between the read and the write of an
// update leaves the update asking for a status the entry no longer has.
func TestContentHandler_Update_RefusesAStatusChangedWhileItSaves(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"drafts"}, func(t *testing.T, fx schemaContentFixture) {
		id := fx.createStatus(t, "drafts", "published", map[string]any{"title": "first"})
		h := *fx.content
		h.hooks = hooks.NewRegistry()
		attempts := 0
		h.hooks.Register("drafts", hooks.BeforeUpdate, func(context.Context, hooks.Event) error {
			attempts++
			_, err := fx.content.store.SetStatus(fx.ctx, "drafts", uuid.MustParse(id), "draft")
			return err
		})

		rr := fx.put(t, &h, "drafts", id, map[string]any{"title": "second", "_status": "published"})
		require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
		assert.Equal(t, 1, attempts, "the retry reached the subscribers")
		got := dataOf(t, fx.get(t, "drafts", id))
		assert.Equal(t, "first", got["title"])
		assert.Equal(t, "draft", got["_status"])
	})
}
