package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A create or an update that carries a many_to_many writes its links with the
// entry, and the array replaces the set the way the relations route does. A
// has_one or a has_many keeps its key on the related entry, so neither route
// can write it from this side, and a body that carries one is refused rather
// than stored without it.

// linked reads the ids a many_to_many links through the relations route.
func (fx schemaContentFixture) linked(t *testing.T, schema, id, field string) []string {
	t.Helper()
	params := map[string]string{"schema": schema, "id": id, "field": field}
	rr := fx.send(t, fx.ctx, http.MethodGet, "/api/v1/content/"+schema+"/"+id+"/relations/"+field,
		params, nil, fx.content.ListRelations)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out), rr.Body.String())
	ids := make([]string, 0, len(out.Data))
	for _, item := range out.Data {
		ids = append(ids, item.ID)
	}
	return ids
}

// assertFieldRefused checks a 422 that names field alone, under code.
func assertFieldRefused(t *testing.T, rr *httptest.ResponseRecorder, field, code string) {
	t.Helper()
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	var body struct {
		Errors []struct {
			Field   string `json:"field"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body), rr.Body.String())
	require.Len(t, body.Errors, 1, rr.Body.String())
	assert.Equal(t, field, body.Errors[0].Field)
	assert.Equal(t, code, body.Errors[0].Code)
	assert.Contains(t, body.Errors[0].Message, field)
}

func TestContentRelationWrites_ManyToManyInTheEntryBody(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"essays"}, func(t *testing.T, fx schemaContentFixture) {
		rf := newRelationTenancyFixture(t, fx)
		second := createdID(t, fx.create(t, "topics", map[string]any{"name": "Second"}))

		essay := createdID(t, fx.create(t, "essays", map[string]any{
			"title": "Linked", "topics": []string{rf.ownTopic, second},
		}))
		t.Run("create writes the links", func(t *testing.T) {
			assert.ElementsMatch(t, []string{rf.ownTopic, second}, fx.linked(t, "essays", essay, "topics"))
		})

		t.Run("update that omits the field leaves the links", func(t *testing.T) {
			rr := fx.update(t, "essays", essay, map[string]any{"title": "Renamed"})
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.ElementsMatch(t, []string{rf.ownTopic, second}, fx.linked(t, "essays", essay, "topics"))
		})

		t.Run("update replaces the set", func(t *testing.T) {
			rr := fx.update(t, "essays", essay, map[string]any{"topics": []string{second}})
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.Equal(t, []string{second}, fx.linked(t, "essays", essay, "topics"))
		})

		t.Run("update with an empty list clears the set", func(t *testing.T) {
			rr := fx.update(t, "essays", essay, map[string]any{"title": "Cleared", "topics": []string{}})
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.Empty(t, fx.linked(t, "essays", essay, "topics"))
		})

		for name, target := range map[string]string{
			"another tenant's topic": rf.theirTopic,
			"a topic nobody holds":   rf.nowhere,
		} {
			t.Run("create naming "+name+" is refused as the relations route refuses it", func(t *testing.T) {
				routed := rf.setRelations(t, "essays", essay, "topics", []string{rf.ownTopic, target})
				assertRelationRefused(t, routed, "topics")

				rr := fx.create(t, "essays", map[string]any{"title": "Refused", "topics": []string{rf.ownTopic, target}})
				assertRelationRefused(t, rr, "topics")
				assert.JSONEq(t, routed.Body.String(), rr.Body.String())
				assert.NotContains(t, rf.essayTitles(t), "Refused", "the entry is not stored without its links")
			})

			t.Run("update naming "+name+" is refused and leaves the links", func(t *testing.T) {
				require.Equal(t, http.StatusNoContent, rf.setRelations(t, "essays", essay, "topics", []string{second}).Code)
				rr := fx.update(t, "essays", essay, map[string]any{"title": "Refused", "topics": []string{target}})
				assertRelationRefused(t, rr, "topics")
				assert.Equal(t, []string{second}, fx.linked(t, "essays", essay, "topics"))
				assert.NotContains(t, rf.essayTitles(t), "Refused", "the entry is not changed without its links")
			})
		}

		t.Run("a value that is not a list of ids is refused", func(t *testing.T) {
			for _, value := range []any{"not a list", []string{"not an id"}, []any{map[string]any{"id": uuid.NewString()}}} {
				rr := fx.create(t, "essays", map[string]any{"title": "Malformed", "topics": value})
				assertFieldRefused(t, rr, "topics", "VALIDATION_UUID")
			}
			assert.NotContains(t, rf.essayTitles(t), "Malformed")
		})
	})
}

func TestContentRelationWrites_HasOneAndHasManyAreRefused(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"related"}, func(t *testing.T, fx schemaContentFixture) {
		comment := uuid.NewString()
		post := createdID(t, fx.create(t, "rf_posts", map[string]any{"title": "Kept"}))
		before := fx.rowCount(t, "rf_posts")

		for field, value := range map[string]any{
			"comments": []string{comment},
			"lead":     comment,
			"sources":  []string{},
		} {
			t.Run("create carrying "+field, func(t *testing.T) {
				rr := fx.create(t, "rf_posts", map[string]any{"title": "Refused", field: value})
				assertFieldRefused(t, rr, field, "VALIDATION_RELATION_NOT_WRITABLE")
				assert.Equal(t, before, fx.rowCount(t, "rf_posts"))
			})

			t.Run("update carrying "+field, func(t *testing.T) {
				rr := fx.update(t, "rf_posts", post, map[string]any{"title": "Refused", field: value})
				assertFieldRefused(t, rr, field, "VALIDATION_RELATION_NOT_WRITABLE")
				got := fx.get(t, "rf_posts", post)
				require.Equal(t, http.StatusOK, got.Code, got.Body.String())
				assert.Contains(t, got.Body.String(), `"Kept"`)
			})
		}
	})
}
