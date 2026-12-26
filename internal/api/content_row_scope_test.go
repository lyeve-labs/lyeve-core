package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

func init() {
	// A type whose rows have owners, a child read through its parent, and a
	// type that links to both.
	contentDefaultSchemas["owned"] = []string{`{
		"name": "own_notes",
		"display_name": "Owned notes",
		"with_created_at": true,
		"with_updated_at": true,
		"with_draft_publish": true,
		"with_owner": true,
		"public_delivery": true,
		"fields": [{"name": "title", "field_type": "text", "required": true}]
	}`, `{
		"name": "own_comments",
		"display_name": "Comments",
		"public_delivery": true,
		"fields": [
			{"name": "body", "field_type": "text", "required": true},
			{"name": "note", "field_type": "relation", "relation_to": "own_notes", "relation_type": "belongs_to"}
		]
	}`, `{
		"name": "own_folders",
		"display_name": "Folders",
		"public_delivery": true,
		"fields": [
			{"name": "name", "field_type": "text", "required": true},
			{"name": "cover", "field_type": "relation", "relation_to": "own_notes", "relation_type": "belongs_to"},
			{"name": "notes", "field_type": "relation", "relation_to": "own_notes", "relation_type": "many_to_many"},
			{"name": "about", "field_type": "relation", "relation_to": "own_comments", "relation_type": "belongs_to"}
		]
	}`}
}

const (
	ownerA = "00000000-0000-0000-0000-00000000000a"
	ownerB = "00000000-0000-0000-0000-00000000000b"
)

// ownerRules grants every action on every type but the ones it denies, and
// narrows the types it names to some of their rows. It records in asked the
// types it was asked to narrow.
type ownerRules struct {
	scopes map[string]core.RowScope
	denied string
	asked  *[]string
	err    error
}

func (c ownerRules) Allowed(_ context.Context, _ []string, schema, _ string) (bool, error) {
	return schema != c.denied, nil
}

func (c ownerRules) RowScope(_ context.Context, _ *core.AuthClaims, schema, _ string) (core.RowScope, error) {
	if c.asked != nil {
		*c.asked = append(*c.asked, schema)
	}
	if c.err != nil {
		return core.RowScope{}, c.err
	}
	if scope, ok := c.scopes[schema]; ok {
		return scope, nil
	}
	return core.RowScope{All: true}, nil
}

// asAccount is a signed-in person below admin.
func asAccount(id string) context.Context {
	claims := &auth.Claims{UserID: id, Roles: []string{"editor"}}
	return context.WithValue(tenant.WithID(context.Background(), "t1"), auth.ClaimsKey, claims)
}

// ownedRows runs fn on each dialect with a1 owned by A and b1 owned by B,
// under rules that hold everyone below admin to the notes they own.
func ownedRows(t *testing.T, fn func(t *testing.T, fx schemaContentFixture, a1, b1 string)) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachDialectWithSchemas(t, []string{"owned"}, func(t *testing.T, fx schemaContentFixture) {
		t.Cleanup(func() {
			_, _ = fx.pool.Exec(context.Background(), "DROP TABLE "+core.PivotTableName("own_folders", "own_notes"))
		})
		fx.content.perms = fakeProvider{ownerRules{scopes: map[string]core.RowScope{
			"own_notes":    {Own: true},
			"own_comments": {Parent: "note"},
		}}}
		fn(t, fx, fx.createAs(t, ownerA, "own_notes", "a1"), fx.createAs(t, ownerB, "own_notes", "b1"))
	})
}

func (fx schemaContentFixture) createAs(t *testing.T, account, schema, title string) string {
	t.Helper()
	rr := fx.send(t, asAccount(account), http.MethodPost, "/api/v1/content/"+schema, map[string]string{"schema": schema},
		map[string]any{"data": map[string]any{"title": title}}, fx.content.Create)
	return createdID(t, rr)
}

// at sends a request for one row of schema.
func (fx schemaContentFixture) at(t *testing.T, ctx context.Context, method, schema, id, rest string, params map[string]string, body any, serve func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	all := map[string]string{"schema": schema, "id": id}
	for k, v := range params {
		all[k] = v
	}
	return fx.send(t, ctx, method, "/api/v1/content/"+schema+"/"+id+rest, all, body, serve)
}

func (fx schemaContentFixture) list(t *testing.T, ctx context.Context, schema, query string) []string {
	t.Helper()
	return listedIDs(t, fx.send(t, ctx, http.MethodGet, "/api/v1/content/"+schema+query, map[string]string{"schema": schema}, nil, fx.content.List))
}

func TestContentRows_ListServesOnlyTheCallersOwn(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, b1 string) {
		for _, query := range []string{"", "?sort=created_at", "?filters[title][ne]=x", "?limit=1", "?sort=-created_at&limit=1"} {
			// Each list is asked twice, so the second is the cached one.
			for range 2 {
				assert.Equal(t, []string{a1}, fx.list(t, asAccount(ownerA), "own_notes", query), query)
				assert.Equal(t, []string{b1}, fx.list(t, asAccount(ownerB), "own_notes", query), query)
			}
		}
		assert.Empty(t, fx.list(t, asAccount(ownerA), "own_notes", "?filters[title]=b1"))
		assert.ElementsMatch(t, []string{a1, b1}, fx.list(t, fx.ctx, "own_notes", ""), "a super admin reads every row")
		admin := context.WithValue(fx.ctx, auth.ClaimsKey, &auth.Claims{UserID: uuid.NewString(), Roles: []string{"admin"}})
		assert.ElementsMatch(t, []string{a1, b1}, fx.list(t, admin, "own_notes", ""), "an admin reads every row")
		assert.Empty(t, fx.list(t, asKey("content:read"), "own_notes", ""), "a key has no person, so it owns nothing")

		other := context.WithValue(asAccount(ownerA), auth.ClaimsKey, &auth.Claims{UserID: ownerA, Roles: []string{"editor"}})
		assert.Empty(t, fx.list(t, tenant.WithID(other, "t2"), "own_notes", ""), "owning a row does not carry it into another tenant")
	})
}

func TestContentRows_CursorPagesHoldOnlyTheCallersOwn(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, b1 string) {
		want := []string{a1}
		for range 4 {
			want = append(want, fx.createAs(t, ownerA, "own_notes", "a"))
			fx.createAs(t, ownerB, "own_notes", "b")
		}
		for _, sort := range []string{"", "&sort=created_at", "&sort=-created_at"} {
			var got []string
			cursor := ""
			for page := 0; page < 10; page++ {
				rr := fx.send(t, asAccount(ownerA), http.MethodGet, "/api/v1/content/own_notes/cursor?limit=2"+sort+"&cursor="+cursor,
					map[string]string{"schema": "own_notes"}, nil, fx.content.ListCursor)
				got = append(got, cursorIDs(t, rr)...)
				var next struct {
					Cursor string `json:"next_cursor"`
				}
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &next))
				if cursor = next.Cursor; cursor == "" {
					break
				}
			}
			assert.ElementsMatch(t, want, got, "sort %q", sort)
		}
		rr := fx.send(t, asAccount(ownerA), http.MethodGet, "/api/v1/content/own_notes/cursor?sort=created_at&cursor="+b1,
			map[string]string{"schema": "own_notes"}, nil, fx.content.ListCursor)
		assert.Equal(t, http.StatusBadRequest, rr.Code, "another owner's row is no place to continue from")
	})
}

func TestContentRows_AnotherOwnersRowIsNotFound(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, b1 string) {
		asA := asAccount(ownerA)
		fx.content.revisions = &revisionProvider{s: &memRevisions{}}
		change := map[string]any{"data": map[string]any{"title": "taken"}}
		// B's edit leaves a revision, and a super admin's read warms the cache.
		rr := fx.at(t, asAccount(ownerB), http.MethodPut, "own_notes", b1, "", nil, map[string]any{"data": map[string]any{"title": "b1 again"}}, fx.content.Update)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		before := fx.get(t, "own_notes", b1).Body.String()
		revs, err := fx.content.revisions.RecordRevisionStore().ListRecordRevisions(fx.ctx, "own_notes", uuid.MustParse(b1))
		require.NoError(t, err)
		require.Len(t, revs, 1)
		rev := map[string]string{"rev_id": revs[0].ID.String()}

		for name, call := range map[string]func(id string) *httptest.ResponseRecorder{
			"get": func(id string) *httptest.ResponseRecorder {
				return fx.at(t, asA, http.MethodGet, "own_notes", id, "", nil, nil, fx.content.Get)
			},
			"update": func(id string) *httptest.ResponseRecorder {
				return fx.at(t, asA, http.MethodPut, "own_notes", id, "", nil, change, fx.content.Update)
			},
			"update naming an owner": func(id string) *httptest.ResponseRecorder {
				return fx.at(t, asA, http.MethodPut, "own_notes", id, "", nil, map[string]any{"data": map[string]any{"_owner": ownerA}}, fx.content.Update)
			},
			"delete": func(id string) *httptest.ResponseRecorder {
				return fx.at(t, asA, http.MethodDelete, "own_notes", id, "", nil, nil, fx.content.Delete)
			},
			"publish": func(id string) *httptest.ResponseRecorder {
				return fx.at(t, asA, http.MethodPut, "own_notes", id, "/publish", nil, nil, fx.content.Publish)
			},
			"unpublish": func(id string) *httptest.ResponseRecorder {
				return fx.at(t, asA, http.MethodPut, "own_notes", id, "/unpublish", nil, nil, fx.content.Unpublish)
			},
			"revisions": func(id string) *httptest.ResponseRecorder {
				return fx.at(t, asA, http.MethodGet, "own_notes", id, "/revisions", nil, nil, fx.content.ListRevisions)
			},
			"restore": func(id string) *httptest.ResponseRecorder {
				return fx.at(t, asA, http.MethodPut, "own_notes", id, "/revisions/x/restore", rev, nil, fx.content.RestoreRevision)
			},
		} {
			theirs, missing := call(b1), call(uuid.NewString())
			assert.Equal(t, http.StatusNotFound, theirs.Code, "%s: %s", name, theirs.Body.String())
			assert.Equal(t, missing.Body.String(), theirs.Body.String(), "%s tells another owner's row from a missing one", name)
		}
		assert.JSONEq(t, before, fx.get(t, "own_notes", b1).Body.String(), "another owner's row changed")

		// The same calls answer the owner.
		require.Equal(t, http.StatusOK, fx.at(t, asA, http.MethodGet, "own_notes", a1, "", nil, nil, fx.content.Get).Code)
		rr = fx.at(t, asA, http.MethodPut, "own_notes", a1, "", nil, change, fx.content.Update)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, ownerA, dataOf(t, rr)["_owner"], "an update keeps the owner")
		require.Equal(t, http.StatusNoContent, fx.at(t, asA, http.MethodPut, "own_notes", a1, "/unpublish", nil, nil, fx.content.Unpublish).Code)
		revs, err = fx.content.revisions.RecordRevisionStore().ListRecordRevisions(fx.ctx, "own_notes", uuid.MustParse(a1))
		require.NoError(t, err)
		require.NotEmpty(t, revs)
		rr = fx.at(t, asA, http.MethodPut, "own_notes", a1, "/revisions/x/restore", map[string]string{"rev_id": revs[0].ID.String()}, nil, fx.content.RestoreRevision)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, ownerA, dataOf(t, rr)["_owner"], "a restore keeps the owner")
		require.Equal(t, http.StatusOK, fx.at(t, asA, http.MethodGet, "own_notes", a1, "/revisions", nil, nil, fx.content.ListRevisions).Code)
		require.Equal(t, http.StatusNoContent, fx.at(t, asA, http.MethodDelete, "own_notes", a1, "", nil, nil, fx.content.Delete).Code)
	})
}

func TestContentRows_RelationsReachOnlyTheCallersOwn(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, b1 string) {
		asA := asAccount(ownerA)
		folder := createdID(t, fx.create(t, "own_folders", map[string]any{"name": "shared", "cover": b1}))
		field := map[string]string{"field": "notes"}
		link := func(ctx context.Context, ids ...string) *httptest.ResponseRecorder {
			return fx.at(t, ctx, http.MethodPut, "own_folders", folder, "/relations/notes", field, map[string]any{"ids": ids}, fx.content.SetRelations)
		}
		require.Equal(t, http.StatusNoContent, link(fx.ctx, a1, b1).Code)

		rr := fx.at(t, asA, http.MethodGet, "own_folders", folder, "/relations/notes", field, nil, fx.content.ListRelations)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var related struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
			Total int `json:"total"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &related))
		require.Len(t, related.Data, 1)
		assert.Equal(t, a1, related.Data[0].ID)
		assert.Equal(t, 1, related.Total, "the total counts a row the caller cannot see")

		// Populate: null for the one relation, left out of the list.
		rr = fx.at(t, asA, http.MethodGet, "own_folders", folder, "?populate=cover,notes", nil, nil, fx.content.Get)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		data := dataOf(t, rr)
		assert.Nil(t, data["cover"])
		notes, _ := data["notes"].([]any)
		assert.Len(t, notes, 1)
		assert.NotContains(t, rr.Body.String(), `"b1"`)
		rr = fx.at(t, asAccount(ownerB), http.MethodGet, "own_folders", folder, "?populate=cover", nil, nil, fx.content.Get)
		cover, _ := dataOf(t, rr)["cover"].(map[string]any)
		require.NotNil(t, cover, rr.Body.String())
		assert.Equal(t, "b1", cover["title"])

		// A link to another owner's row is refused as a link to no row is.
		post := func(cover string) *httptest.ResponseRecorder {
			return fx.send(t, asA, http.MethodPost, "/api/v1/content/own_folders", map[string]string{"schema": "own_folders"},
				map[string]any{"data": map[string]any{"name": "x", "cover": cover}}, fx.content.Create)
		}
		assert.Equal(t, http.StatusUnprocessableEntity, link(asA, a1, b1).Code)
		assert.Equal(t, link(asA, uuid.NewString()).Body.String(), link(asA, b1).Body.String())
		assert.Equal(t, http.StatusUnprocessableEntity, post(b1).Code)
		assert.Equal(t, post(uuid.NewString()).Body.String(), post(b1).Body.String())
		assert.Equal(t, http.StatusUnprocessableEntity, fx.at(t, asA, http.MethodPut, "own_folders", folder, "", nil,
			map[string]any{"data": map[string]any{"cover": b1}}, fx.content.Update).Code)
		rr = post(a1)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		require.Equal(t, http.StatusNoContent, link(asA, a1).Code)
	})
}

// A rule can narrow a type to every row and still not grant it, so a link
// into a type the caller may not read answers as a link to no row does.
func TestContentRows_LinkIntoATypeTheCallerMayNotReadIsRefused(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, _ string) {
		folder := createdID(t, fx.create(t, "own_folders", map[string]any{"name": "f"}))
		fx.content.perms = fakeProvider{ownerRules{denied: "own_notes"}}
		asA := asAccount(ownerA)
		for name, link := range map[string]func(id string) *httptest.ResponseRecorder{
			"create": func(id string) *httptest.ResponseRecorder {
				return fx.send(t, asA, http.MethodPost, "/api/v1/content/own_folders", map[string]string{"schema": "own_folders"},
					map[string]any{"data": map[string]any{"name": "x", "cover": id}}, fx.content.Create)
			},
			"update": func(id string) *httptest.ResponseRecorder {
				return fx.at(t, asA, http.MethodPut, "own_folders", folder, "", nil, map[string]any{"data": map[string]any{"cover_id": id}}, fx.content.Update)
			},
			"set relations": func(id string) *httptest.ResponseRecorder {
				return fx.at(t, asA, http.MethodPut, "own_folders", folder, "/relations/notes", map[string]string{"field": "notes"},
					map[string]any{"ids": []string{id}}, fx.content.SetRelations)
			},
		} {
			known, missing := link(a1), link(uuid.NewString())
			assert.Equal(t, http.StatusUnprocessableEntity, known.Code, "%s: %s", name, known.Body.String())
			assert.Equal(t, missing.Body.String(), known.Body.String(), "%s confirms the row exists", name)
		}
	})
}

// A rule can cost a membership read, so a write asks only about the types it
// links to.
func TestContentRows_WriteResolvesOnlyTheTypesItLinksTo(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, _ string) {
		folder := createdID(t, fx.create(t, "own_folders", map[string]any{"name": "f"}))
		var asked []string
		fx.content.perms = fakeProvider{ownerRules{asked: &asked, scopes: map[string]core.RowScope{"own_notes": {Own: true}}}}
		asA := asAccount(ownerA)
		targets := func(body map[string]any, want ...string) {
			t.Helper()
			asked = nil
			rr := fx.at(t, asA, http.MethodPut, "own_folders", folder, "", nil, map[string]any{"data": body}, fx.content.Update)
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.Equal(t, append([]string{"own_folders"}, want...), asked)
		}
		targets(map[string]any{"name": "g"})
		targets(map[string]any{"cover": a1}, "own_notes")
		targets(map[string]any{"cover_id": a1}, "own_notes")
		targets(map[string]any{"about": nil}, "own_comments")

		asked = nil
		rr := fx.at(t, asA, http.MethodPut, "own_folders", folder, "/relations/notes", map[string]string{"field": "notes"},
			map[string]any{"ids": []string{a1}}, fx.content.SetRelations)
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Equal(t, []string{"own_folders", "own_notes"}, asked)

		// A subscriber can add a link the body did not name, and the write is
		// held to the caller's reach there too.
		fx.content.hooks.RegisterDynamic("own_folders", hooks.BeforeUpdate, func(_ context.Context, ev hooks.Event) error {
			ev.Data["cover_id"] = a1
			return nil
		})
		targets(map[string]any{"name": "h"}, "own_notes")
	})
}

func TestContentRows_PathFilterFindsNothingInAnothersRow(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, b1 string) {
		folder := createdID(t, fx.create(t, "own_folders", map[string]any{"name": "f", "cover": b1}))
		rr := fx.at(t, fx.ctx, http.MethodPut, "own_folders", folder, "/relations/notes", map[string]string{"field": "notes"},
			map[string]any{"ids": []string{b1}}, fx.content.SetRelations)
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		for _, path := range []string{"cover.title", "notes.title"} {
			query := "?filters[" + path + "]="
			assert.Equal(t, []string{folder}, fx.list(t, asAccount(ownerB), "own_folders", query+"b1"), path)
			assert.Empty(t, fx.list(t, asAccount(ownerA), "own_folders", query+"b1"), path)
			// A negated condition says as little: the two titles answer alike.
			assert.Equal(t, fx.list(t, asAccount(ownerA), "own_folders", "?filters["+path+"][ne]=nobody"),
				fx.list(t, asAccount(ownerA), "own_folders", "?filters["+path+"][ne]=b1"), path)
		}
	})
}

func TestContentRows_StreamCarriesOnlyTheCallersOwn(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, b1 string) {
		var deleted []map[string]any
		fx.content.hooks.RegisterDynamic("own_notes", hooks.AfterDelete, func(_ context.Context, ev hooks.Event) error {
			deleted = append(deleted, ev.Data)
			return nil
		})
		stream := openStreamAs(t, fx.content, asAccount(ownerA), "own_notes")
		change := map[string]any{"data": map[string]any{"title": "changed"}}
		for _, row := range []struct{ owner, id string }{{ownerB, b1}, {ownerA, a1}} {
			ctx := asAccount(row.owner)
			require.Equal(t, http.StatusOK, fx.at(t, ctx, http.MethodPut, "own_notes", row.id, "", nil, change, fx.content.Update).Code)
			require.Equal(t, http.StatusNoContent, fx.at(t, ctx, http.MethodDelete, "own_notes", row.id, "", nil, nil, fx.content.Delete).Code)
		}
		// B's events were published first, so A's delete arriving last shows
		// that neither of them was sent.
		require.Eventually(t, func() bool { return len(stream.events(t)) >= 2 }, 5*time.Second, 10*time.Millisecond, "the owner's own events never arrived")
		for _, ev := range stream.events(t) {
			assert.Equal(t, ownerA, ev["data"].(map[string]any)["_owner"], stream.String())
		}
		assert.Len(t, stream.events(t), 2)
		require.Len(t, deleted, 2)
		assert.Equal(t, ownerB, deleted[0]["_owner"], "a delete event carries the owner the row had")
	})
}

func TestContentRows_OwnerInABodyIsRefused(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, _ string) {
		schema := map[string]string{"schema": "own_notes"}
		row := map[string]any{"title": "planted", "_owner": ownerB}
		for _, ctx := range []context.Context{asAccount(ownerA), fx.ctx} {
			before := len(fx.list(t, fx.ctx, "own_notes", ""))
			for name, rr := range map[string]*httptest.ResponseRecorder{
				"create": fx.send(t, ctx, http.MethodPost, "/api/v1/content/own_notes", schema, map[string]any{"data": row}, fx.content.Create),
				"bulk": fx.send(t, ctx, http.MethodPost, "/api/v1/content/own_notes/bulk", schema,
					map[string]any{"items": []any{map[string]any{"title": "fine"}, row}}, fx.content.BulkCreate),
				"update": fx.at(t, ctx, http.MethodPut, "own_notes", a1, "", nil, map[string]any{"data": row}, fx.content.Update),
			} {
				assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, "%s: %s", name, rr.Body.String())
				assert.Contains(t, rr.Body.String(), `"field":"_owner"`, name)
			}
			assert.Len(t, fx.list(t, fx.ctx, "own_notes", ""), before, "a refused write stored a row")
		}
		assert.Equal(t, ownerA, dataOf(t, fx.get(t, "own_notes", a1))["_owner"])
	})
}

// A client that reads a row, changes a field and sends the row back sends its
// owner too, and the owner it read moves nothing.
func TestContentRows_UpdateTakesTheOwnerItRead(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, _ string) {
		put := func(ctx context.Context, data map[string]any) *httptest.ResponseRecorder {
			return fx.at(t, ctx, http.MethodPut, "own_notes", a1, "", nil, map[string]any{"data": data}, fx.content.Update)
		}
		for _, ctx := range []context.Context{asAccount(ownerA), fx.ctx} {
			row := dataOf(t, fx.at(t, ctx, http.MethodGet, "own_notes", a1, "", nil, nil, fx.content.Get))
			require.Equal(t, ownerA, row["_owner"])
			rr := put(ctx, map[string]any{"title": "sent back", "_owner": row["_owner"]})
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.Equal(t, ownerA, dataOf(t, rr)["_owner"])
			assert.Equal(t, "sent back", dataOf(t, rr)["title"])
			assert.Equal(t, http.StatusUnprocessableEntity, put(ctx, map[string]any{"_owner": nil}).Code, "a null empties the owner")
			assert.Equal(t, http.StatusUnprocessableEntity, put(ctx, map[string]any{"_owner": "someone"}).Code)
		}

		// A mask that hides the owner is not a way to guess it.
		fx.content.perms = fakeProvider{ownerHidden{ownerRules{scopes: map[string]core.RowScope{"own_notes": {Own: true}}}}}
		right, wrong := put(asAccount(ownerA), map[string]any{"_owner": ownerA}), put(asAccount(ownerA), map[string]any{"_owner": ownerB})
		assert.Equal(t, http.StatusUnprocessableEntity, right.Code)
		assert.Equal(t, wrong.Body.String(), right.Body.String())

		_, err := fx.pool.Exec(fx.ctx, "UPDATE "+domain.TableName("own_notes")+" SET _owner = NULL WHERE id = $1", uuid.MustParse(a1))
		require.NoError(t, err)
		fx.content.store.FlushCaches(fx.ctx)
		rr := put(fx.ctx, map[string]any{"title": "nobody's", "_owner": nil})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, http.StatusUnprocessableEntity, put(fx.ctx, map[string]any{"_owner": ownerA}).Code, "a row with no owner is not given one")
	})
}

// ownerHidden is ownerRules with a field rule that hides the owner.
type ownerHidden struct{ ownerRules }

func (ownerHidden) FieldMask(context.Context, []string, string) ([]string, error) {
	return []string{core.ContentOwnerKey}, nil
}

func TestContentRows_NewRowBelongsToThePersonWhoMadeIt(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, _ string) {
		schema := map[string]string{"schema": "own_notes"}
		assert.Equal(t, ownerA, dataOf(t, fx.get(t, "own_notes", a1))["_owner"])
		bulk := map[string]any{"items": []any{map[string]any{"title": "one"}, map[string]any{"title": "two"}}}
		rr := fx.send(t, asAccount(ownerA), http.MethodPost, "/api/v1/content/own_notes/bulk", schema, bulk, fx.content.BulkCreate)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		assert.Equal(t, 2, strings.Count(rr.Body.String(), ownerA))
		assert.Len(t, fx.list(t, asAccount(ownerA), "own_notes", ""), 3)

		// A caller with no person cannot make a row nobody but an admin reads.
		total := len(fx.list(t, fx.ctx, "own_notes", ""))
		key := asKey("content:write")
		fx.content.perms = fakeProvider{ownerRules{}}
		one := map[string]any{"data": map[string]any{"title": "by a key"}}
		assert.Equal(t, http.StatusForbidden, fx.send(t, key, http.MethodPost, "/api/v1/content/own_notes", schema, one, fx.content.Create).Code)
		assert.Equal(t, http.StatusForbidden, fx.send(t, key, http.MethodPost, "/api/v1/content/own_notes/bulk", schema, bulk, fx.content.BulkCreate).Code)
		assert.Len(t, fx.list(t, fx.ctx, "own_notes", ""), total)

		// An admin's key may, and the row has no owner rather than the key's id.
		claims := &core.AuthClaims{UserID: uuid.NewString(), Roles: []string{"admin"}, IsAPIKey: true}
		adminKey := context.WithValue(tenant.WithID(context.Background(), "t1"), core.ClaimsKey, claims)
		rr = fx.send(t, adminKey, http.MethodPost, "/api/v1/content/own_notes", schema, one, fx.content.Create)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		assert.Nil(t, dataOf(t, rr)["_owner"])

		// A write no request made stamps no owner, whatever its data says.
		item, err := fx.content.store.Insert(tenant.WithID(context.Background(), "t1"), "own_notes", map[string]any{"title": "job", "_owner": ownerB})
		require.NoError(t, err)
		assert.Nil(t, item.Data["_owner"])
	})
}

// Rules that never learned about rows cannot vouch for a type whose rows have
// owners, and keep every type without them as it was.
func TestContentRows_RulesWithoutRowScopesCloseAnOwnedType(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, _ string) {
		folder := createdID(t, fx.create(t, "own_folders", map[string]any{"name": "f"}))
		fx.content.perms = fakeProvider{fakeChecker{allow: true}}
		assert.Empty(t, fx.list(t, asAccount(ownerA), "own_notes", ""))
		assert.Equal(t, http.StatusNotFound, fx.at(t, asAccount(ownerA), http.MethodGet, "own_notes", a1, "", nil, nil, fx.content.Get).Code)
		rr := fx.send(t, asAccount(ownerA), http.MethodPost, "/api/v1/content/own_notes", map[string]string{"schema": "own_notes"},
			map[string]any{"data": map[string]any{"title": "x"}}, fx.content.Create)
		assert.Equal(t, http.StatusForbidden, rr.Code)
		assert.Equal(t, []string{folder}, fx.list(t, asAccount(ownerA), "own_folders", ""))
	})
}

func TestContentRows_ChildIsReadThroughItsParent(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, b1 string) {
		mine := createdID(t, fx.create(t, "own_comments", map[string]any{"body": "on a1", "note": a1}))
		theirs := createdID(t, fx.create(t, "own_comments", map[string]any{"body": "on b1", "note": b1}))
		createdID(t, fx.create(t, "own_comments", map[string]any{"body": "on nothing"}))
		asA := asAccount(ownerA)
		for range 2 {
			assert.Equal(t, []string{mine}, fx.list(t, asA, "own_comments", ""))
			assert.Equal(t, []string{theirs}, fx.list(t, asAccount(ownerB), "own_comments", ""))
		}
		assert.Equal(t, http.StatusOK, fx.at(t, asA, http.MethodGet, "own_comments", mine, "", nil, nil, fx.content.Get).Code)
		assert.Equal(t, http.StatusNotFound, fx.at(t, asA, http.MethodGet, "own_comments", theirs, "", nil, nil, fx.content.Get).Code)
		// The parent opens a read and no write.
		assert.Equal(t, http.StatusNotFound, fx.at(t, asA, http.MethodDelete, "own_comments", mine, "", nil, nil, fx.content.Delete).Code)
		// The child follows its parent out of reach at once.
		_, err := fx.pool.Exec(fx.ctx, "UPDATE "+domain.TableName("own_notes")+" SET _owner = NULL WHERE id = $1", uuid.MustParse(a1))
		require.NoError(t, err)
		assert.Empty(t, fx.list(t, asA, "own_comments", ""))
	})
}

func TestContentRows_DeliveryServesNoOwnedType(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, _ string) {
		comment := createdID(t, fx.create(t, "own_comments", map[string]any{"body": "on a1", "note": a1}))
		folder := createdID(t, fx.create(t, "own_folders", map[string]any{"name": "f", "cover": a1, "about": comment}))
		anon := tenant.WithID(context.Background(), "t1")
		get := func(schema, id string, serve func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
			return fx.send(t, anon, http.MethodGet, "/api/v1/delivery/"+schema, map[string]string{"schema": schema, "id": id}, nil, serve)
		}
		assert.Equal(t, http.StatusNotFound, get("own_notes", "", fx.content.DeliveryList).Code)
		assert.Equal(t, http.StatusNotFound, get("own_notes", a1, fx.content.DeliveryGet).Code)
		rr := get("own_folders", folder, fx.content.DeliveryGet)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.NotContains(t, rr.Body.String(), a1, "the link names an owned row")

		// A child read through its parent keeps no owner itself, and a caller
		// nobody knows reaches no parent.
		assert.Equal(t, http.StatusNotFound, get("own_comments", "", fx.content.DeliveryList).Code)
		assert.Equal(t, http.StatusNotFound, get("own_comments", comment, fx.content.DeliveryGet).Code)
		assert.NotContains(t, rr.Body.String(), comment, "the link names a comment on an owned row")
		fx.content.perms = fakeProvider{ownerRules{}}
		assert.Equal(t, http.StatusOK, get("own_comments", comment, fx.content.DeliveryGet).Code, "no rule narrows the type")
		fx.content.perms = fakeProvider{ownerRules{err: errors.New("rule store down")}}
		assert.Equal(t, http.StatusServiceUnavailable, get("own_comments", comment, fx.content.DeliveryGet).Code)
	})
}

// A row moved out of reach between the read and the write that raced it is
// missing to the retry too.
func TestContentRows_RetryAfterARaceJudgesTheRowAgain(t *testing.T) {
	ownedRows(t, func(t *testing.T, fx schemaContentFixture, a1, _ string) {
		r := httptest.NewRequest(http.MethodPut, "/", nil).WithContext(asAccount(ownerA))
		id := uuid.MustParse(a1)
		reach := core.RowReach{Owner: uuid.MustParse(ownerA)}
		existing, err := fx.content.reachedRow(r, "own_notes", id, reach)
		require.NoError(t, err)
		saves := 0
		_, _, err = fx.content.saveRacing(r, "own_notes", id, existing, reach, func(*domain.Content) (*domain.Content, error) {
			saves++
			_, err := fx.pool.Exec(fx.ctx, "UPDATE "+domain.TableName("own_notes")+" SET _owner = NULL WHERE id = $1", id)
			require.NoError(t, err)
			return nil, db.ErrContentConflict
		})
		require.ErrorIs(t, err, domain.ErrNotFound)
		assert.Equal(t, 1, saves)
	})
}
