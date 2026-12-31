package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A write whose fields are not under data is refused. The decoder passes over
// a key it does not know, so a create sent flat would otherwise store an entry
// with every field null, and an update sent flat would answer 200 and change
// nothing. The type has no required field, so no rule refuses it either.
func TestContentHandler_Writes_RefuseABodyWithoutData(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"fixtures"}, func(t *testing.T, fx schemaContentFixture) {
		send := func(method, schema, id, body string, serve http.HandlerFunc) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, "/api/v1/content/"+schema, strings.NewReader(body))
			r = chiCtx(r.WithContext(fx.ctx), map[string]string{"schema": schema, "id": id})
			rr := httptest.NewRecorder()
			serve(rr, r)
			return rr
		}
		id := createdID(t, fx.create(t, "fixtures", map[string]any{"title": "first"}))
		before := fx.rowCount(t, "fixtures")

		for _, body := range []string{`{"title":"Hello"}`, `{}`, `{"data":null}`, `{"data":null,"title":"Hello"}`, `null`} {
			for name, rr := range map[string]*httptest.ResponseRecorder{
				"create": send(http.MethodPost, "fixtures", "", body, fx.content.Create),
				"update": send(http.MethodPut, "fixtures", id, body, fx.content.Update),
			} {
				require.Equal(t, http.StatusBadRequest, rr.Code, "%s %s: %s", name, body, rr.Body.String())
				assert.Contains(t, rr.Body.String(), "in a data object", "%s %s", name, body)
			}
		}
		assert.Equal(t, before, fx.rowCount(t, "fixtures"), "a refused create stored an entry")
		assert.Equal(t, "first", dataOf(t, fx.get(t, "fixtures", id))["title"])

		// An empty object is an entry with no values, and a client that sends
		// back the whole entry it read still saves it.
		createdID(t, send(http.MethodPost, "fixtures", "", `{"data":{}}`, fx.content.Create))
		rr := send(http.MethodPut, "fixtures", id, `{"id":"`+id+`","data":{"title":"second"},"created_at":"2026-01-01T00:00:00Z"}`, fx.content.Update)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, "second", dataOf(t, rr)["title"])
	})
}

// A relation write replaces every link of its field, so a body with no ids
// list is refused rather than read as an empty one, which clears them.
func TestContentHandler_SetRelations_RefusesABodyWithoutIDs(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"essays"}, func(t *testing.T, fx schemaContentFixture) {
		topic := fx.createStatus(t, "topics", "published", map[string]any{"name": "Go"})
		essay := fx.createStatus(t, "essays", "published", map[string]any{"title": "first"})
		set := func(body any) *httptest.ResponseRecorder {
			return fx.send(t, fx.ctx, http.MethodPut, "/api/v1/content/essays/"+essay+"/relations/topics",
				map[string]string{"schema": "essays", "id": essay, "field": "topics"}, body, fx.content.SetRelations)
		}
		require.Equal(t, http.StatusNoContent, set(map[string]any{"ids": []string{topic}}).Code)

		for _, body := range []any{map[string]any{}, map[string]any{"ids": nil}, map[string]any{"topics": []string{topic}}} {
			rr := set(body)
			assert.Equal(t, http.StatusBadRequest, rr.Code, "%v: %s", body, rr.Body.String())
			assert.Contains(t, rr.Body.String(), "in an ids list", "%v", body)
			assert.Equal(t, []string{topic}, fx.linked(t, "essays", essay, "topics"), "%v removed the links", body)
		}
		require.Equal(t, http.StatusNoContent, set(map[string]any{"ids": []string{}}).Code)
		assert.Empty(t, fx.linked(t, "essays", essay, "topics"), "an empty list clears them")
	})
}

func TestContentHandler_BulkCreate_RefusesANullItem(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"fixtures"}, func(t *testing.T, fx schemaContentFixture) {
		rr := fx.send(t, fx.ctx, http.MethodPost, "/api/v1/content/fixtures/bulk", map[string]string{"schema": "fixtures"},
			map[string]any{"items": []any{map[string]any{"title": "first"}, nil}}, fx.content.BulkCreate)
		assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		assert.Zero(t, fx.rowCount(t, "fixtures"), "a refused batch stored an entry")
	})
}
