package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// documentedBody is the part of a request body's schema the tests build a
// body from.
type documentedBody struct {
	Type       string                    `json:"type"`
	Required   []string                  `json:"required"`
	Properties map[string]documentedBody `json:"properties"`
	Items      *documentedBody           `json:"items"`
	MaxItems   int                       `json:"maxItems"`
}

// contentOperation is the documented operation at path and method.
func contentOperation(t *testing.T, path, method string) (documentedBody, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(buildOpenAPIDoc([]string{"essays"}, nil, openAPIOptions{}))
	require.NoError(t, err)
	var doc struct {
		Paths map[string]map[string]struct {
			RequestBody struct {
				Content map[string]struct {
					Schema documentedBody `json:"schema"`
				} `json:"content"`
			} `json:"requestBody"`
			Responses map[string]any `json:"responses"`
		} `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	op, ok := doc.Paths[path][method]
	require.True(t, ok, "%s %s is not documented", method, path)
	return op.RequestBody.Content["application/json"].Schema, op.Responses
}

// bodyOf builds a body in the shape schema documents, with item as each entry
// of its one required list.
func bodyOf(t *testing.T, schema documentedBody, item any, n int) any {
	t.Helper()
	items := make([]any, n)
	for i := range items {
		items[i] = item
	}
	if schema.Type == "array" {
		return items
	}
	require.Equal(t, "object", schema.Type)
	require.Len(t, schema.Required, 1)
	require.Equal(t, "array", schema.Properties[schema.Required[0]].Type)
	return map[string]any{schema.Required[0]: items}
}

// A body in the documented shape is one the handler takes, and each answer it
// gives here is documented, so a client generated from the document works.
func TestOpenAPI_ContentListBodiesAreTheOnesTheHandlersRead(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"essays"}, func(t *testing.T, fx schemaContentFixture) {
		const base = "/api/v1/content/essays"
		bulk, answers := contentOperation(t, "/api/v1/content/{schema}/bulk", "post")
		post := func(body any) int {
			t.Helper()
			rr := fx.send(t, fx.ctx, http.MethodPost, base+"/bulk", map[string]string{"schema": "essays"}, body, fx.content.BulkCreate)
			assert.Contains(t, answers, strconv.Itoa(rr.Code), rr.Body.String())
			return rr.Code
		}
		entry := map[string]any{"title": "one"}
		assert.Equal(t, http.StatusCreated, post(bodyOf(t, bulk, entry, 2)))
		limit := bulk.Properties["items"].MaxItems
		require.Positive(t, limit)
		assert.Equal(t, http.StatusCreated, post(bodyOf(t, bulk, entry, limit)))
		assert.Equal(t, http.StatusBadRequest, post(bodyOf(t, bulk, entry, limit+1)))
		assert.Equal(t, http.StatusBadRequest, post(bodyOf(t, bulk, entry, 0)))
		assert.Equal(t, http.StatusBadRequest, post([]any{entry}))

		topic := fx.createStatus(t, "topics", "published", map[string]any{"name": "Go"})
		essay := fx.createStatus(t, "essays", "published", map[string]any{"title": "linked"})
		links, answers := contentOperation(t, "/api/v1/content/{schema}/{id}/relations/{field}", "put")
		put := func(body any) int {
			t.Helper()
			rr := fx.send(t, fx.ctx, http.MethodPut, base+"/"+essay+"/relations/topics",
				map[string]string{"schema": "essays", "id": essay, "field": "topics"}, body, fx.content.SetRelations)
			assert.Contains(t, answers, strconv.Itoa(rr.Code), rr.Body.String())
			return rr.Code
		}
		assert.Equal(t, http.StatusNoContent, put(bodyOf(t, links, topic, 1)))
		assert.Equal(t, []string{topic}, fx.linked(t, "essays", essay, "topics"))
		assert.Equal(t, http.StatusBadRequest, put(map[string]any{}))
		assert.Equal(t, http.StatusUnprocessableEntity, put(bodyOf(t, links, uuid.NewString(), 1)))
		assert.Equal(t, http.StatusNoContent, put(bodyOf(t, links, topic, 0)))
		assert.Empty(t, fx.linked(t, "essays", essay, "topics"))
	})
}
