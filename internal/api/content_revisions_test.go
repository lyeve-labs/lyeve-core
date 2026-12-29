package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/internal/i18n"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// Revision history belongs to a plugin. The engine writes a snapshot before
// every update and reads one back to restore it, and answers honestly when
// nothing keeps them: an empty list would say the record was never edited.

// memRevisions is the registered store as the handlers see it, holding rows
// in memory rather than in the plugin's table.
type memRevisions struct {
	mu   sync.Mutex
	rows []core.RecordRevision
}

func (m *memRevisions) SaveRecordRevision(_ context.Context, schemaName string, recordID uuid.UUID, data map[string]any, actor *uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows = append(m.rows, core.RecordRevision{
		ID: uuid.New(), SchemaName: schemaName, RecordID: recordID,
		Data: data, CreatedBy: actor, CreatedAt: time.Now(),
	})
	return nil
}

func (m *memRevisions) ListRecordRevisions(_ context.Context, schemaName string, recordID uuid.UUID) ([]core.RecordRevision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []core.RecordRevision
	for i := len(m.rows) - 1; i >= 0; i-- {
		if m.rows[i].SchemaName == schemaName && m.rows[i].RecordID == recordID {
			out = append(out, m.rows[i])
		}
	}
	return out, nil
}

func (m *memRevisions) GetRecordRevision(_ context.Context, id uuid.UUID) (core.RecordRevision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		if r.ID == id {
			return r, nil
		}
	}
	return core.RecordRevision{}, core.ErrRecordRevisionNotFound
}

// revisionProvider is the host as the content handler sees it: whatever the
// plugin registered last, nil included.
type revisionProvider struct{ s core.RecordRevisionStore }

func (p *revisionProvider) RecordRevisionStore() core.RecordRevisionStore { return p.s }

func (fx schemaContentFixture) listRevisions(t *testing.T, h *ContentHandler, schema, id string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/content/"+schema+"/"+id+"/revisions", nil)
	r = chiCtx(r.WithContext(fx.ctx), map[string]string{"schema": schema, "id": id})
	rr := httptest.NewRecorder()
	h.ListRevisions(rr, r)
	return rr
}

func (fx schemaContentFixture) restoreRevision(t *testing.T, h *ContentHandler, schema, id, revID string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPut, "/api/v1/content/"+schema+"/"+id+"/revisions/"+revID+"/restore", nil)
	r = chiCtx(r.WithContext(fx.ctx), map[string]string{"schema": schema, "id": id, "rev_id": revID})
	rr := httptest.NewRecorder()
	h.RestoreRevision(rr, r)
	return rr
}

func TestContentHandler_Revisions_WithoutAPluginSayNotAvailable(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "notes", map[string]any{
			"title": "First", "body": "first",
		}))

		// The handler carries no provider at all, which is the kernel-only
		// build: nothing ever called WithRecordRevisionStore.
		rr := fx.listRevisions(t, fx.content, "notes", id)
		assert.Equal(t, http.StatusServiceUnavailable, rr.Code,
			"an empty list reads as a record nobody has edited, which is data loss wearing a 200")
		assert.NotContains(t, rr.Body.String(), "[]")

		rr = fx.restoreRevision(t, fx.content, "notes", id, uuid.New().String())
		assert.Equal(t, http.StatusServiceUnavailable, rr.Code)

		// A registered provider that answers nil is the same state: the
		// plugin stopped, or never started.
		h := *fx.content
		h.revisions = &revisionProvider{}
		assert.Equal(t, http.StatusServiceUnavailable, fx.listRevisions(t, &h, "notes", id).Code)

		// The write path is unaffected. An update with nowhere to record
		// history still succeeds, because the history is the secondary record.
		rr = fx.update(t, "notes", id, map[string]any{"body": "second"})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	})
}

func TestContentHandler_Revisions_WithAPluginRecordRestoreAndList(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "notes", map[string]any{
			"title": "First", "body": "first",
		}))

		h := *fx.content
		h.revisions = &revisionProvider{s: &memRevisions{}}
		wired := fx

		// Route the update through the handler that can reach the store.
		wired.content = &h
		require.Equal(t, http.StatusOK, wired.update(t, "notes", id, map[string]any{"body": "second"}).Code)

		rr := fx.listRevisions(t, &h, "notes", id)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var revs []core.RecordRevision
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &revs))
		require.Len(t, revs, 1, "the update snapshots the state it replaced")
		assert.Equal(t, "first", revs[0].Data["body"])
		assert.Equal(t, "notes", revs[0].SchemaName)

		rr = fx.restoreRevision(t, &h, "notes", id, revs[0].ID.String())
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		var out struct {
			Data map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(fx.get(t, "notes", id).Body.Bytes(), &out))
		assert.Equal(t, "first", out.Data["body"], "the restore wrote the snapshot back")

		rr = fx.listRevisions(t, &h, "notes", id)
		require.Equal(t, http.StatusOK, rr.Code)
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &revs))
		assert.Len(t, revs, 2, "the restore snapshots what it overwrote")
	})
}

func TestContentHandler_Revisions_UnknownRevisionIsNotFound(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "notes", map[string]any{
			"title": "First", "body": "first",
		}))
		h := *fx.content
		h.revisions = &revisionProvider{s: &memRevisions{}}
		assert.Equal(t, http.StatusNotFound,
			fx.restoreRevision(t, &h, "notes", id, uuid.New().String()).Code)
	})
}

// refusingRevisions is a store whose plugin keeps some history behind a
// license: it lists nothing and refuses every read with the refusal that
// names what is missing.
type refusingRevisions struct{ memRevisions }

func (*refusingRevisions) GetRecordRevision(context.Context, uuid.UUID) (core.RecordRevision, error) {
	return core.RecordRevision{}, &core.NotGrantedError{Plugin: "widgets", Feature: "feature:widgets_history"}
}

func TestContentHandler_Revisions_RefusalNamesTheFeatureAndEmptyListIsAnArray(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "notes", map[string]any{
			"title": "First", "body": "first",
		}))

		h := *fx.content
		h.revisions = &revisionProvider{s: &refusingRevisions{}}

		rr := fx.listRevisions(t, &h, "notes", id)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.JSONEq(t, "[]", rr.Body.String(), "a record with no history lists an empty array, not null")

		rr = fx.restoreRevision(t, &h, "notes", id, uuid.New().String())
		require.Equal(t, http.StatusPaymentRequired, rr.Code, rr.Body.String())
		var body map[string]any
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		assert.Equal(t, "payment_required", body["error"])
		assert.Equal(t, "widgets", body["plugin"])
		assert.Equal(t, "feature:widgets_history", body["feature"])
	})
}

// A restore writes back every field the revision holds, so the content rules
// read it as an update of those fields. A rule added after the revision was
// taken refuses the restore with the answer that update gets, and rules that
// cannot answer refuse it as unavailable. Either way nothing is stored.
func TestContentHandler_RestoreRevision_ChecksContentRules(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "notes", map[string]any{
			"title": "First", "body": "first",
		}))
		revs := &memRevisions{}
		h := *fx.content
		h.revisions = &revisionProvider{s: revs}
		wired := fx
		wired.content = &h
		require.Equal(t, http.StatusOK, wired.update(t, "notes", id, map[string]any{"body": "second"}).Code)
		require.Len(t, revs.rows, 1)
		revID := revs.rows[0].ID.String()

		t.Run("a rule the revision breaks answers as an update", func(t *testing.T) {
			fx.rules.refuse = map[string]core.SchemaValidationError{"body": {
				Field: "body", Code: "SCHEMA_VALIDATION_ENUM", Rule: "enum",
				Params: map[string]any{"values": "second"},
			}}
			t.Cleanup(func() { fx.rules.refuse = nil })

			for _, ctx := range []context.Context{fx.ctx, i18n.WithLocale(fx.ctx, i18n.LocaleFR)} {
				at := wired
				at.ctx = ctx
				restored := at.restoreRevision(t, &h, "notes", id, revID)
				require.Equal(t, http.StatusUnprocessableEntity, restored.Code, restored.Body.String())
				updated := at.update(t, "notes", id, revs.rows[0].Data)
				require.Equal(t, http.StatusUnprocessableEntity, updated.Code, updated.Body.String())
				assert.Equal(t, updated.Header().Get("Content-Type"), restored.Header().Get("Content-Type"))
				assert.JSONEq(t, updated.Body.String(), restored.Body.String())
			}
		})

		t.Run("rules that cannot answer refuse it as unavailable", func(t *testing.T) {
			for name, rules := range map[string]core.ContentRules{
				"no rules":        nil,
				"rules that fail": failingRules{err: core.ErrConflict},
			} {
				unchecked := h
				unchecked.rules = rules
				rr := fx.restoreRevision(t, &unchecked, "notes", id, revID)
				assert.Equal(t, http.StatusServiceUnavailable, rr.Code, name+": "+rr.Body.String())
			}
		})

		assert.Equal(t, "second", dataOf(t, fx.get(t, "notes", id))["body"], "a refused restore wrote the revision back")
		assert.Len(t, revs.rows, 1, "a refused restore recorded the state it did not replace")
	})
}

func TestContentHandler_Revisions_RestoreRefusesAnotherRecordsRevision(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes", "surveys"}, func(t *testing.T, fx schemaContentFixture) {
		h := *fx.content
		store := &memRevisions{}
		h.revisions = &revisionProvider{s: store}
		wired := fx
		wired.content = &h

		target := createdID(t, fx.create(t, "notes", map[string]any{"title": "Target", "body": "target"}))
		sibling := createdID(t, fx.create(t, "notes", map[string]any{"title": "Sibling", "body": "sibling"}))
		survey := fx.createSurvey(t)
		require.Equal(t, http.StatusOK, wired.update(t, "notes", sibling, map[string]any{"body": "sibling 2"}).Code)
		require.Equal(t, http.StatusOK, wired.update(t, "surveys", survey, map[string]any{"name": "Renamed"}).Code)

		var siblingRev, surveyRev core.RecordRevision
		for _, rev := range store.rows {
			switch rev.SchemaName {
			case "notes":
				siblingRev = rev
			case "surveys":
				surveyRev = rev
			}
		}
		require.Equal(t, sibling, siblingRev.RecordID.String())
		require.Equal(t, survey, surveyRev.RecordID.String())

		assert.Equal(t, http.StatusNotFound,
			fx.restoreRevision(t, &h, "notes", target, siblingRev.ID.String()).Code,
			"a revision of another record of the same type")
		assert.Equal(t, http.StatusNotFound,
			fx.restoreRevision(t, &h, "notes", target, surveyRev.ID.String()).Code,
			"a revision of a record of another type")

		var out struct {
			Data map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(fx.get(t, "notes", target).Body.Bytes(), &out))
		assert.Equal(t, "target", out.Data["body"], "a refused restore writes nothing")
	})
}

// A restore is an update of every field the revision holds, so a
// before_update subscriber that refuses an update refuses the restore, and
// nothing is written.
func TestContentHandler_RestoreRevision_AsksBeforeUpdate(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "notes", map[string]any{
			"title": "First", "body": "first",
		}))
		revs := &memRevisions{}
		h := *fx.content
		h.revisions = &revisionProvider{s: revs}
		wired := fx
		wired.content = &h
		require.Equal(t, http.StatusOK, wired.update(t, "notes", id, map[string]any{"body": "second"}).Code)
		require.Len(t, revs.rows, 1)

		var asked, told []hooks.Event
		h.hooks.Register("notes", hooks.BeforeUpdate, func(_ context.Context, e hooks.Event) error {
			asked = append(asked, e)
			return errors.New("not here")
		})
		h.hooks.Register("notes", hooks.AfterUpdate, func(_ context.Context, e hooks.Event) error {
			told = append(told, e)
			return nil
		})
		rr := fx.restoreRevision(t, &h, "notes", id, revs.rows[0].ID.String())
		assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
		require.Len(t, asked, 1, "the restore asked no before_update subscriber")
		assert.Empty(t, told, "a refused restore published an after_update event")
		assert.Equal(t, "first", asked[0].Data["body"])
		assert.Equal(t, "second", asked[0].OldData["body"])
		assert.Equal(t, "second", dataOf(t, fx.get(t, "notes", id))["body"], "a refused restore wrote the revision back")
		assert.Len(t, revs.rows, 1, "a refused restore recorded the state it did not replace")
	})
}

// A restore changes what a reader sees as an update does, so a subscriber
// that keeps a copy (a search index, a webhook, a response cache) hears of
// it with the document as a read returns it and the data it replaced.
func TestContentHandler_RestoreRevision_PublishesAfterUpdate(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "notes", map[string]any{
			"title": "First", "body": "first",
		}))
		revs := &memRevisions{}
		h := *fx.content
		h.revisions = &revisionProvider{s: revs}
		wired := fx
		wired.content = &h
		require.Equal(t, http.StatusOK, wired.update(t, "notes", id, map[string]any{"body": "second"}).Code)
		require.Len(t, revs.rows, 1)

		var told []hooks.Event
		h.hooks.Register("notes", hooks.AfterUpdate, func(_ context.Context, e hooks.Event) error {
			told = append(told, e)
			return nil
		})
		rr := fx.restoreRevision(t, &h, "notes", id, revs.rows[0].ID.String())
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		require.Len(t, told, 1, "the restore published no after_update event")
		ev := told[0]
		assert.Equal(t, "notes", ev.Schema)
		assert.Equal(t, id, ev.RecordID)
		assert.Equal(t, "first", ev.Data["body"], "the event carries the restored data")
		assert.Equal(t, "second", ev.OldData["body"], "the event carries the data the restore replaced")
		assert.Equal(t, sortedKeys(readDocument(t, fx, "notes", id)), sortedKeys(ev.Data))
	})
}

// A restore answers with the entry as an update does, so an after_response
// subscriber sees the restored data and what it removes stays out of the answer.
func TestContentHandler_RestoreRevision_RunsAfterResponse(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "notes", map[string]any{
			"title": "First", "body": "first",
		}))
		revs := &memRevisions{}
		h := *fx.content
		h.revisions = &revisionProvider{s: revs}
		wired := fx
		wired.content = &h
		require.Equal(t, http.StatusOK, wired.update(t, "notes", id, map[string]any{"body": "second"}).Code)
		require.Len(t, revs.rows, 1)

		var methods []string
		var bodies []any
		h.hooks.Register("notes", hooks.AfterResponse, func(_ context.Context, e hooks.Event) error {
			methods = append(methods, e.Method)
			bodies = append(bodies, e.Data["body"])
			delete(e.Data, "body")
			return nil
		})
		rr := fx.restoreRevision(t, &h, "notes", id, revs.rows[0].ID.String())
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		assert.Equal(t, []string{"update"}, methods, "the restore ran no after_response subscriber")
		assert.Equal(t, []any{"first"}, bodies, "the subscriber sees the restored data")
		answer := dataOf(t, rr)
		assert.Equal(t, "First", answer["title"])
		assert.NotContains(t, answer, "body", "the answer carries a field the subscriber removed")
	})
}

// The restore has committed before its after_update subscribers run, so one
// that fails is logged and the caller still gets the restored entry.
func TestContentHandler_RestoreRevision_FailingAfterUpdateStillAnswers(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "notes", map[string]any{
			"title": "First", "body": "first",
		}))
		revs := &memRevisions{}
		h := *fx.content
		h.revisions = &revisionProvider{s: revs}
		wired := fx
		wired.content = &h
		require.Equal(t, http.StatusOK, wired.update(t, "notes", id, map[string]any{"body": "second"}).Code)
		require.Len(t, revs.rows, 1)

		calls := 0
		h.hooks.Register("notes", hooks.AfterUpdate, func(context.Context, hooks.Event) error {
			calls++
			return errors.New("index unavailable")
		})
		rr := fx.restoreRevision(t, &h, "notes", id, revs.rows[0].ID.String())
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, 1, calls, "the failing subscriber was never called")
		assert.Equal(t, "first", dataOf(t, rr)["body"], "the answer is the restored entry")
		assert.Equal(t, "first", dataOf(t, fx.get(t, "notes", id))["body"], "the restore stands")
	})
}
