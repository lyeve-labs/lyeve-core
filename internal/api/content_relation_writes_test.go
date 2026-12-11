package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A create or an update that carries a many_to_many writes its links with the
// entry, and the array replaces the set the way the relations route does. A
// has_one or a has_many keeps its key on the related entry, so neither route
// can write it from this side: a value equal to what a read returns changes
// nothing and is accepted, and any other value is refused rather than
// dropped. An entry read with or without populate saves back unchanged.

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
			for _, value := range []any{"not a list", []string{"not an id"}, []any{map[string]any{"name": "an entry without an id"}}} {
				rr := fx.create(t, "essays", map[string]any{"title": "Malformed", "topics": value})
				assertFieldRefused(t, rr, "topics", "VALIDATION_UUID")
			}
			assert.NotContains(t, rf.essayTitles(t), "Malformed")
		})
	})
}

// populated reads an entry with populate and answers its data.
func (fx schemaContentFixture) populated(t *testing.T, schema, id, populate string) map[string]any {
	t.Helper()
	target := "/api/v1/content/" + schema + "/" + id
	if populate != "" {
		target += "?populate=" + populate
	}
	rr := fx.send(t, fx.ctx, http.MethodGet, target, map[string]string{"schema": schema, "id": id}, nil, fx.content.Get)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var out struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out), rr.Body.String())
	return out.Data
}

// populatedIDs is the id of each populated entry in a to-many value.
func populatedIDs(t *testing.T, v any) []string {
	t.Helper()
	list, ok := v.([]any)
	require.True(t, ok, "%T is no list", v)
	ids := make([]string, 0, len(list))
	for _, item := range list {
		ids = append(ids, item.(map[string]any)["id"].(string))
	}
	return ids
}

// relatedPost is a post of the related set with two tags linked and two
// comments pointing back.
type relatedPost struct {
	post, tag1, tag2, c1, c2, company string
}

func newRelatedPost(t *testing.T, fx schemaContentFixture) relatedPost {
	t.Helper()
	var rp relatedPost
	rp.tag1 = createdID(t, fx.create(t, "rf_tags", map[string]any{"slug": "one"}))
	rp.tag2 = createdID(t, fx.create(t, "rf_tags", map[string]any{"slug": "two"}))
	rp.company = createdID(t, fx.create(t, "rf_companies", map[string]any{"name": "Acme"}))
	rp.post = createdID(t, fx.create(t, "rf_posts", map[string]any{"title": "Kept"}))
	params := map[string]string{"schema": "rf_posts", "id": rp.post, "field": "tags"}
	rr := fx.send(t, fx.ctx, http.MethodPut, "/api/v1/content/rf_posts/"+rp.post+"/relations/tags", params,
		map[string]any{"ids": []string{rp.tag1, rp.tag2}}, fx.content.SetRelations)
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	rp.c1 = createdID(t, fx.create(t, "rf_comments", map[string]any{"body": "c1", "post": rp.post}))
	rp.c2 = createdID(t, fx.create(t, "rf_comments", map[string]any{"body": "c2", "post": rp.post}))
	return rp
}

func TestContentRelationWrites_ManyToManyTakesPopulatedEntries(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"related"}, func(t *testing.T, fx schemaContentFixture) {
		rp := newRelatedPost(t, fx)
		entry := func(id string) map[string]any { return map[string]any{"id": id, "slug": "ignored"} }

		post := createdID(t, fx.create(t, "rf_posts", map[string]any{
			"title": "Objects", "tags": []any{entry(rp.tag1), rp.tag2},
		}))
		assert.ElementsMatch(t, []string{rp.tag1, rp.tag2}, fx.linked(t, "rf_posts", post, "tags"))

		rr := fx.update(t, "rf_posts", post, map[string]any{"tags": []any{entry(rp.tag2)}})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, []string{rp.tag2}, fx.linked(t, "rf_posts", post, "tags"))

		for name, value := range map[string]any{
			"an entry without an id": []any{map[string]any{"slug": "one"}},
			"an entry with a bad id": []any{map[string]any{"id": "not an id"}},
			"one entry, not a list":  entry(rp.tag1),
			"a number in the list":   []any{7},
		} {
			t.Run(name, func(t *testing.T) {
				rr := fx.update(t, "rf_posts", post, map[string]any{"title": "Malformed", "tags": value})
				assertFieldRefused(t, rr, "tags", "VALIDATION_UUID")
				assert.Equal(t, []string{rp.tag2}, fx.linked(t, "rf_posts", post, "tags"))
			})
		}
	})
}

func TestContentRelationWrites_InverseRelationsAcceptWhatIsStored(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"related"}, func(t *testing.T, fx schemaContentFixture) {
		rp := newRelatedPost(t, fx)
		lead := fx.populated(t, "rf_posts", rp.post, "lead")["lead"].(map[string]any)["id"].(string)
		other := rp.c1
		if lead == rp.c1 {
			other = rp.c2
		}
		obj := func(id string) map[string]any { return map[string]any{"id": id, "body": "ignored"} }

		accepted := map[string]map[string]any{
			"create with nothing pointing back": nil,
			"has_many as stored, ids":           {"comments": []any{rp.c2, rp.c1}},
			"has_many as stored, entries":       {"comments": []any{obj(rp.c1), obj(rp.c2)}},
			"has_one as a read returns it":      {"lead": obj(lead)},
			"has_one as an id":                  {"lead": lead},
			"has_many with no key back, empty":  {"sources": []any{}},
		}
		for name, data := range accepted {
			t.Run("accepts "+name, func(t *testing.T) {
				if data == nil {
					id := createdID(t, fx.create(t, "rf_posts", map[string]any{
						"title": "New", "comments": []any{}, "lead": nil, "sources": []any{},
					}))
					assert.NotEmpty(t, id)
					return
				}
				data["title"] = "Renamed " + name
				rr := fx.update(t, "rf_posts", rp.post, data)
				require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
				assert.ElementsMatch(t, []string{rp.c1, rp.c2}, populatedIDs(t, fx.populated(t, "rf_posts", rp.post, "comments")["comments"]))
			})
		}

		before := fx.rowCount(t, "rf_posts")
		refused := map[string]map[string]any{
			"has_many with one entry dropped":   {"comments": []any{rp.c1}},
			"has_many emptied":                  {"comments": []any{}},
			"has_many as null":                  {"comments": nil},
			"has_one naming another entry":      {"lead": other},
			"has_one emptied":                   {"lead": nil},
			"has_many with no key back, filled": {"sources": []any{rp.company}},
		}
		for name, data := range refused {
			field := ""
			for k := range data {
				field = k
			}
			t.Run("refuses an update with "+name, func(t *testing.T) {
				data["title"] = "Refused"
				rr := fx.update(t, "rf_posts", rp.post, data)
				assertFieldRefused(t, rr, field, "VALIDATION_RELATION_NOT_WRITABLE")
				assert.Contains(t, rr.Body.String(), "belongs_to")
				assert.NotEqual(t, "Refused", fx.populated(t, "rf_posts", rp.post, "")["title"])
			})
		}
		t.Run("refuses a create naming an entry that points elsewhere", func(t *testing.T) {
			rr := fx.create(t, "rf_posts", map[string]any{"title": "Refused", "comments": []any{rp.c1}})
			assertFieldRefused(t, rr, "comments", "VALIDATION_RELATION_NOT_WRITABLE")
			rr = fx.create(t, "rf_posts", map[string]any{"title": "Refused", "lead": rp.c1})
			assertFieldRefused(t, rr, "lead", "VALIDATION_RELATION_NOT_WRITABLE")
			assert.Equal(t, before, fx.rowCount(t, "rf_posts"))
		})
	})
}

// An entry read with or without populate and sent back unchanged saves, and
// its links and the entries pointing back stay as they were.
func TestContentRelationWrites_ReadThenSaveRoundTrip(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"related"}, func(t *testing.T, fx schemaContentFixture) {
		rp := newRelatedPost(t, fx)
		for _, populate := range []string{"", "tags", "tags,comments,lead"} {
			t.Run("populate="+populate, func(t *testing.T) {
				data := fx.populated(t, "rf_posts", rp.post, populate)
				rr := fx.update(t, "rf_posts", rp.post, data)
				require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
				assert.ElementsMatch(t, []string{rp.tag1, rp.tag2}, fx.linked(t, "rf_posts", rp.post, "tags"))
				assert.ElementsMatch(t, []string{rp.c1, rp.c2},
					populatedIDs(t, fx.populated(t, "rf_posts", rp.post, "comments")["comments"]))
			})
		}
		t.Run("a changed has_many is refused", func(t *testing.T) {
			data := fx.populated(t, "rf_posts", rp.post, "tags,comments,lead")
			data["comments"] = data["comments"].([]any)[:1]
			rr := fx.update(t, "rf_posts", rp.post, data)
			assertFieldRefused(t, rr, "comments", "VALIDATION_RELATION_NOT_WRITABLE")
		})
		t.Run("a changed many_to_many is written", func(t *testing.T) {
			data := fx.populated(t, "rf_posts", rp.post, "tags,comments,lead")
			data["tags"] = data["tags"].([]any)[:1]
			kept := data["tags"].([]any)[0].(map[string]any)["id"].(string)
			rr := fx.update(t, "rf_posts", rp.post, data)
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.Equal(t, []string{kept}, fx.linked(t, "rf_posts", rp.post, "tags"))
		})
	})
}

func TestContentRelationWrites_BulkCreate(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"related"}, func(t *testing.T, fx schemaContentFixture) {
		rp := newRelatedPost(t, fx)
		bulk := func(items ...map[string]any) *httptest.ResponseRecorder {
			return fx.send(t, fx.ctx, http.MethodPost, "/api/v1/content/rf_posts/bulk", map[string]string{"schema": "rf_posts"},
				map[string]any{"items": items}, fx.content.BulkCreate)
		}

		rr := bulk(
			map[string]any{"title": "B1", "tags": []any{rp.tag1}, "comments": []any{}, "lead": nil},
			map[string]any{"title": "B2", "tags": []any{map[string]any{"id": rp.tag2}}},
		)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		var out []struct {
			ID   string         `json:"id"`
			Data map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out), rr.Body.String())
		require.Len(t, out, 2)
		assert.Equal(t, []string{rp.tag1}, fx.linked(t, "rf_posts", out[0].ID, "tags"))
		assert.Equal(t, []string{rp.tag2}, fx.linked(t, "rf_posts", out[1].ID, "tags"))

		before := fx.rowCount(t, "rf_posts")
		for field, value := range map[string]any{"comments": []any{rp.c1}, "lead": rp.c1, "tags": []any{"not an id"}} {
			t.Run("refuses the batch for "+field, func(t *testing.T) {
				rr := bulk(map[string]any{"title": "B3"}, map[string]any{"title": "B4", field: value})
				code := "VALIDATION_RELATION_NOT_WRITABLE"
				if field == "tags" {
					code = "VALIDATION_UUID"
				}
				assertFieldRefused(t, rr, field, code)
				assert.Equal(t, before, fx.rowCount(t, "rf_posts"), "the batch lands whole or not at all")
			})
		}
	})
}

// A many_to_many from a type to itself has no pivot, so it keeps no links,
// and every write that carries it is refused naming the field.
func TestContentRelationWrites_SelfManyToManyIsRefused(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"related"}, func(t *testing.T, fx schemaContentFixture) {
		post := createdID(t, fx.create(t, "rf_posts", map[string]any{"title": "Kept"}))
		before := fx.rowCount(t, "rf_posts")

		rr := fx.create(t, "rf_posts", map[string]any{"title": "Refused", "related": []any{post}})
		assertFieldRefused(t, rr, "related", "VALIDATION_RELATION_SELF_LINK")

		rr = fx.update(t, "rf_posts", post, map[string]any{"title": "Refused", "related": []any{}})
		assertFieldRefused(t, rr, "related", "VALIDATION_RELATION_SELF_LINK")

		rr = fx.send(t, fx.ctx, http.MethodPost, "/api/v1/content/rf_posts/bulk", map[string]string{"schema": "rf_posts"},
			map[string]any{"items": []map[string]any{{"title": "Refused", "related": []any{post}}}}, fx.content.BulkCreate)
		assertFieldRefused(t, rr, "related", "VALIDATION_RELATION_SELF_LINK")

		assert.Equal(t, before, fx.rowCount(t, "rf_posts"))
		assert.Equal(t, "Kept", fx.populated(t, "rf_posts", post, "")["title"])
	})
}
