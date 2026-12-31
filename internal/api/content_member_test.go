package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// siteLists is the content types each site opens to its members.
type siteLists map[string][]string

func (s siteLists) MemberTypes(_ context.Context, tenant, site string) ([]string, error) {
	if tenant != "t1" {
		return nil, nil
	}
	return s[site], nil
}

type brokenSiteLists struct{}

func (brokenSiteLists) MemberTypes(context.Context, string, string) ([]string, error) {
	return nil, errors.New("connection refused")
}

// memberRig is the content API over a fixture's types, called with the tokens
// of people signed in to a site.
type memberRig struct {
	t      *testing.T
	fx     schemaContentFixture
	router http.Handler
}

func newMemberRig(t *testing.T, fx schemaContentFixture, rules ownerRules, types core.MemberTypeSource, opts ...RouterOption) memberRig {
	t.Helper()
	router, err := NewAPIRouter(fx.pool, testConfig(), nil, append(opts, WithLifetime(testLifetime(t)),
		WithSchemaSource(fx.eng.SchemaSource()), WithContentRules(fx.rules), WithContentValueShaper(fx.rules),
		WithPermissionChecker(fakeProvider{rules}), WithMemberTypes(types))...)
	require.NoError(t, err)
	return memberRig{t: t, fx: fx, router: router}
}

// member creates an account of site and returns its id and its token.
func (rg memberRig) member(site string) (id, token string) {
	rg.t.Helper()
	u, err := db.NewUserStore(rg.fx.pool).Create(context.Background(), "member-"+uuid.NewString()+"@example.com", "x", []string{core.RoleSiteMember}, "t1")
	require.NoError(rg.t, err)
	return u.ID.String(), signMember(rg.t, u.ID, "t1", site, u.TokenVersion)
}

func (rg memberRig) call(token, method, path, body string) *httptest.ResponseRecorder {
	rg.t.Helper()
	r := httptest.NewRequest(method, "/api/v1/content/"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	rg.router.ServeHTTP(rec, r)
	return rec
}

func forOwnedTypes(t *testing.T, fn func(t *testing.T, fx schemaContentFixture)) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachDialectWithSchemas(t, []string{"owned"}, func(t *testing.T, fx schemaContentFixture) {
		t.Cleanup(func() {
			_, _ = fx.pool.Exec(context.Background(), "DROP TABLE "+core.PivotTableName("own_folders", "own_notes"))
		})
		fn(t, fx)
	})
}

func TestContent_MemberReadsOnlyTheTypesTheSiteLists(t *testing.T) {
	forOwnedTypes(t, func(t *testing.T, fx schemaContentFixture) {
		note := createdID(t, fx.create(t, "own_notes", map[string]any{"title": "n"}))
		comment := createdID(t, fx.create(t, "own_comments", map[string]any{"body": "c", "note": note}))
		folder := createdID(t, fx.create(t, "own_folders", map[string]any{"name": "f", "cover": note, "about": comment, "notes": []string{note}}))
		lists := siteLists{
			"folders": {"own_folders"},
			"all":     {"own_folders", "own_notes", "own_comments"},
		}
		rg := newMemberRig(t, fx, ownerRules{}, lists)
		_, narrow := rg.member("folders")
		_, wide := rg.member("all")
		_, stranger := rg.member("nowhere")
		get := func(token, path string) *httptest.ResponseRecorder { return rg.call(token, http.MethodGet, path, "") }
		entry := func(rr *httptest.ResponseRecorder) map[string]any {
			t.Helper()
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			var out struct {
				Data map[string]any `json:"data"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
			return out.Data
		}

		assert.Equal(t, []string{folder}, listedIDs(t, get(narrow, "own_folders")))
		assert.Equal(t, []string{folder}, cursorIDs(t, get(narrow, "own_folders/cursor")))
		assert.Equal(t, "f", entry(get(narrow, "own_folders/"+folder))["name"])

		// Every way into the notes and the comments, which only the other
		// site lists.
		for path, refused := range map[string]int{
			"own_notes":         http.StatusForbidden,
			"own_notes/cursor":  http.StatusForbidden,
			"own_notes/" + note: http.StatusForbidden,
			"own_folders/" + folder + "/relations/notes":   http.StatusForbidden,
			"own_folders?filters[cover.title][eq]=n":       http.StatusBadRequest,
			"own_folders?filters[about.note.title][eq]=n":  http.StatusBadRequest,
			"own_folders?filters[about.body][empty]=false": http.StatusBadRequest,
			"own_comments/" + comment + "?populate=note":   http.StatusForbidden,
			"own_comments/cursor?populate=note":            http.StatusForbidden,
		} {
			assert.Equal(t, refused, get(narrow, path).Code, path)
			assert.Equal(t, http.StatusOK, get(wide, path).Code, path)
			assert.Equal(t, http.StatusForbidden, get(stranger, path).Code, path)
		}
		for _, query := range []string{"?populate=cover,about,notes", "?populate=*", "?depth=2"} {
			seen, hidden := entry(get(wide, "own_folders/"+folder+query)), entry(get(narrow, "own_folders/"+folder+query))
			for _, field := range []string{"cover", "about", "notes"} {
				assert.NotEmpty(t, seen[field], "%s %s", query, field)
				assert.Empty(t, hidden[field], "%s %s", query, field)
			}
		}

		none := newMemberRig(t, fx, ownerRules{}, nil)
		assert.Equal(t, http.StatusForbidden, none.call(wide, http.MethodGet, "own_folders", "").Code, "no source is no type")
		broken := newMemberRig(t, fx, ownerRules{}, brokenSiteLists{})
		for _, path := range []string{"own_folders", "own_folders/" + folder, "own_folders/cursor"} {
			assert.Equal(t, http.StatusServiceUnavailable, broken.call(wide, http.MethodGet, path, "").Code, path)
		}
	})
}

func TestContent_MemberWritesOwnRows(t *testing.T) {
	forOwnedTypes(t, func(t *testing.T, fx schemaContentFixture) {
		rules := ownerRules{scopes: map[string]core.RowScope{"own_notes": {Own: true}}}
		rg := newMemberRig(t, fx, rules, siteLists{"notes": {"own_notes"}, "folders": {"own_folders"}})
		idA, a := rg.member("notes")
		_, b := rg.member("notes")
		_, foldersOnly := rg.member("folders")

		created := rg.call(a, http.MethodPost, "own_notes", `{"data":{"title":"a1"}}`)
		id := createdID(t, created)
		var row struct {
			Data map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(created.Body.Bytes(), &row))
		assert.Equal(t, idA, strings.ToLower(row.Data[core.ContentOwnerKey].(string)))
		assert.Equal(t, http.StatusUnprocessableEntity,
			rg.call(a, http.MethodPost, "own_notes", `{"data":{"title":"x","_owner":"`+uuid.NewString()+`"}}`).Code, "a member names no owner")

		own := "own_notes/" + id
		change := `{"data":{"title":"a2"}}`
		assert.Equal(t, http.StatusNotFound, rg.call(b, http.MethodGet, own, "").Code)
		assert.Equal(t, http.StatusNotFound, rg.call(b, http.MethodPut, own, change).Code)
		assert.Equal(t, http.StatusNotFound, rg.call(b, http.MethodDelete, own, "").Code)
		assert.Empty(t, listedIDs(t, rg.call(b, http.MethodGet, "own_notes", "")))

		for _, call := range [][2]string{
			{http.MethodPost, "own_notes"}, {http.MethodPut, own}, {http.MethodDelete, own},
		} {
			assert.Equal(t, http.StatusForbidden, rg.call(foldersOnly, call[0], call[1], change).Code, "%s of a type the site does not list", call)
		}
		assert.Equal(t, http.StatusCreated, rg.call(foldersOnly, http.MethodPost, "own_folders", `{"data":{"name":"f"}}`).Code)
		assert.Equal(t, http.StatusUnprocessableEntity,
			rg.call(foldersOnly, http.MethodPost, "own_folders", `{"data":{"name":"f","cover":"`+id+`"}}`).Code, "a link to a type the site does not list")

		for _, call := range [][3]string{
			{http.MethodPost, "own_notes/bulk", `{"items":[{"title":"x"}]}`},
			{http.MethodPut, "own_folders/" + uuid.NewString() + "/relations/notes", `{"ids":[]}`},
			{http.MethodPut, own + "/publish", `{}`},
			{http.MethodPut, own + "/unpublish", `{}`},
			{http.MethodPut, own + "/revisions/" + uuid.NewString() + "/restore", `{}`},
		} {
			assert.Equal(t, http.StatusUnauthorized, rg.call(a, call[0], call[1], call[2]).Code, "%s %s", call[0], call[1])
		}

		updated := rg.call(a, http.MethodPut, own, change)
		require.Equal(t, http.StatusOK, updated.Code, updated.Body.String())
		assert.Equal(t, http.StatusNoContent, rg.call(a, http.MethodDelete, own, "").Code)

		// The role gate is open to a member and to nobody else below editor.
		u, err := db.NewUserStore(fx.pool).Create(context.Background(), "viewer-"+uuid.NewString()+"@example.com", "x", []string{"viewer"}, "t1")
		require.NoError(t, err)
		session, err := auth.Sign(testConfig().JWTSecret, 900, u.ID, u.Email, u.Roles, "t1", u.TokenVersion, u.CreatedAt)
		require.NoError(t, err)
		assert.Equal(t, http.StatusForbidden, rg.call(session, http.MethodPost, "own_notes", change).Code)
	})
}

// Only staff publish. What a member writes waits as a draft, and a body that
// asks for another status is told so rather than stored without it.
func TestContent_MemberNeverPublishes(t *testing.T) {
	forOwnedTypes(t, func(t *testing.T, fx schemaContentFixture) {
		rg := newMemberRig(t, fx, ownerRules{scopes: map[string]core.RowScope{"own_notes": {Own: true}}},
			siteLists{"site": {"own_notes", "own_folders"}})
		_, member := rg.member("site")
		stored := func(id string) any {
			t.Helper()
			return dataOf(t, fx.get(t, "own_notes", id))["_status"]
		}
		refused := func(rr *httptest.ResponseRecorder, body string) {
			t.Helper()
			assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, "%s: %s", body, rr.Body.String())
			assert.Contains(t, rr.Body.String(), `"field":"_status"`, body)
		}

		for _, body := range []string{`{"data":{"title":"m"}}`, `{"data":{"title":"m","_status":"draft"}}`} {
			rr := rg.call(member, http.MethodPost, "own_notes", body)
			assert.Equal(t, "draft", stored(createdID(t, rr)), body)
			assert.Equal(t, "draft", dataOf(t, rr)["_status"], body)
		}
		before := len(fx.list(t, fx.ctx, "own_notes", "?filters[_status]=published"))
		for _, status := range []string{`"published"`, `"archived"`, `"DRAFT"`, `""`, `null`, `{}`} {
			body := `{"data":{"title":"m","_status":` + status + `}}`
			refused(rg.call(member, http.MethodPost, "own_notes", body), body)
		}
		assert.Len(t, fx.list(t, fx.ctx, "own_notes", "?filters[_status]=published"), before, "a refused create stored nothing")
		assert.Equal(t, http.StatusBadRequest, rg.call(member, http.MethodPost, "own_notes", `{}`).Code, "a body with no data")

		id := createdID(t, rg.call(member, http.MethodPost, "own_notes", `{"data":{"title":"m"}}`))
		own := "own_notes/" + id
		for _, status := range []string{`"published"`, `"archived"`, `null`} {
			body := `{"data":{"title":"changed","_status":` + status + `}}`
			refused(rg.call(member, http.MethodPut, own, body), body)
		}
		assert.Equal(t, "m", dataOf(t, fx.get(t, "own_notes", id))["title"], "a refused update stored nothing")
		rr := rg.call(member, http.MethodPut, own, `{"data":{"title":"sent back","_status":"draft"}}`)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, "draft", stored(id))

		one := map[string]string{"schema": "own_notes", "id": id}
		rr = fx.send(t, fx.ctx, http.MethodPut, "/api/v1/content/"+own+"/publish", one, nil, fx.content.Publish)
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		body := `{"data":{"title":"after","_status":"draft"}}`
		refused(rg.call(member, http.MethodPut, own, body), body)
		for _, body := range []string{`{"data":{"title":"after"}}`, `{"data":{"title":"after","_status":"published"}}`} {
			rr = rg.call(member, http.MethodPut, own, body)
			require.Equal(t, http.StatusOK, rr.Code, "%s: %s", body, rr.Body.String())
			assert.Equal(t, "published", stored(id), "an edit keeps the status staff gave the entry")
		}

		assert.Equal(t, http.StatusCreated, rg.call(member, http.MethodPost, "own_folders", `{"data":{"name":"f"}}`).Code, "a type with no drafts")

		editor, err := db.NewUserStore(fx.pool).Create(context.Background(), "editor-"+uuid.NewString()+"@example.com", "x", []string{"editor"}, "t1")
		require.NoError(t, err)
		staff, err := auth.Sign(testConfig().JWTSecret, 900, editor.ID, editor.Email, editor.Roles, "t1", editor.TokenVersion, editor.CreatedAt)
		require.NoError(t, err)
		for body, want := range map[string]string{
			`{"data":{"title":"s"}}`:                       "published",
			`{"data":{"title":"s","_status":"published"}}`: "published",
			`{"data":{"title":"s","_status":"draft"}}`:     "draft",
		} {
			id := createdID(t, rg.call(staff, http.MethodPost, "own_notes", body))
			assert.Equal(t, want, stored(id), "a staff create of %s", body)
			rr := rg.call(staff, http.MethodPut, "own_notes/"+id, `{"data":{"title":"t","_status":"archived"}}`)
			require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
			assert.Contains(t, rr.Body.String(), "VALIDATION_STATUS_NOT_UPDATABLE")
			assert.Equal(t, want, stored(id), "a staff update leaves the status alone")
		}
	})
}
