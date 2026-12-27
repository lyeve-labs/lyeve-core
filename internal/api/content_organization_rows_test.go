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

	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

func init() {
	// A type whose rows keep an organization, a child read through its parent,
	// and a type that links to it.
	contentDefaultSchemas["shared"] = []string{`{
		"name": "org_cases",
		"display_name": "Cases",
		"with_created_at": true,
		"with_owner": true,
		"with_organization": true,
		"fields": [{"name": "title", "field_type": "text", "required": true}]
	}`, `{
		"name": "org_replies",
		"display_name": "Replies",
		"fields": [
			{"name": "title", "field_type": "text", "required": true},
			{"name": "case", "field_type": "relation", "relation_to": "org_cases", "relation_type": "belongs_to"}
		]
	}`, `{
		"name": "org_boards",
		"display_name": "Boards",
		"fields": [
			{"name": "title", "field_type": "text", "required": true},
			{"name": "cover", "field_type": "relation", "relation_to": "org_cases", "relation_type": "belongs_to"},
			{"name": "cases", "field_type": "relation", "relation_to": "org_cases", "relation_type": "many_to_many"}
		]
	}`, `{
		"name": "org_files",
		"display_name": "Files",
		"with_organization": true,
		"public_delivery": true,
		"fields": [{"name": "title", "field_type": "text", "required": true}]
	}`, `{
		"name": "org_notices",
		"display_name": "Notices",
		"public_delivery": true,
		"fields": [
			{"name": "title", "field_type": "text", "required": true},
			{"name": "file", "field_type": "relation", "relation_to": "org_files", "relation_type": "belongs_to"}
		]
	}`}
}

// organizationBook answers the organization of each account of tenant t1.
type organizationBook struct {
	mu  sync.Mutex
	of  map[string]uuid.UUID
	err error
}

func (b *organizationBook) OrganizationSource() core.OrganizationSource { return b }

func (b *organizationBook) OrganizationOf(ctx context.Context, user uuid.UUID) (uuid.UUID, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return uuid.Nil, b.err
	}
	switch core.TenantIDFromCtx(ctx) {
	case "":
		return uuid.Nil, core.ErrTenantRequired
	case "t1":
	default:
		return uuid.Nil, nil
	}
	return b.of[user.String()], nil
}

func (b *organizationBook) Join(ctx context.Context, org, user, _ uuid.UUID) error {
	if core.TenantIDFromCtx(ctx) == "" {
		return core.ErrTenantRequired
	}
	b.put(user.String(), org)
	return nil
}

func (b *organizationBook) put(account string, org uuid.UUID) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.of[account] = org
}

func (b *organizationBook) fail(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.err = err
}

// organizationRig is the content API with two clients: ann and ben are in one
// organization, cid is in another and dan in none.
type organizationRig struct {
	memberRig
	book               *organizationBook
	acme, globex       uuid.UUID
	ann, ben, cid, dan sitePerson
}

type sitePerson struct{ id, token string }

func forOrganizations(t *testing.T, fn func(t *testing.T, rg organizationRig)) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachDialectWithSchemas(t, []string{"shared"}, func(t *testing.T, fx schemaContentFixture) {
		t.Cleanup(func() {
			_, _ = fx.pool.Exec(context.Background(), "DROP TABLE "+core.PivotTableName("org_boards", "org_cases"))
		})
		rules := ownerRules{scopes: map[string]core.RowScope{"org_cases": {Org: true}, "org_replies": {Parent: "case"}}}
		fx.content.perms = fakeProvider{rules}
		rg := organizationRig{book: &organizationBook{of: map[string]uuid.UUID{}}, acme: uuid.New(), globex: uuid.New()}
		rg.memberRig = newMemberRig(t, fx, rules, siteLists{"s": {"org_cases", "org_replies", "org_boards"}}, WithOrganizations(rg.book))
		for _, person := range []*sitePerson{&rg.ann, &rg.ben, &rg.cid, &rg.dan} {
			person.id, person.token = rg.member("s")
		}
		rg.book.put(rg.ann.id, rg.acme)
		rg.book.put(rg.ben.id, rg.acme)
		rg.book.put(rg.cid.id, rg.globex)
		fn(t, rg)
	})
}

func (rg organizationRig) get(by sitePerson, path string) *httptest.ResponseRecorder {
	return rg.call(by.token, http.MethodGet, path, "")
}

func (rg organizationRig) add(by sitePerson, title string) string {
	rg.t.Helper()
	return createdID(rg.t, rg.call(by.token, http.MethodPost, "org_cases", `{"data":{"title":"`+title+`"}}`))
}

// as is the context of one request by person, for a handler no member's token
// reaches.
func (rg organizationRig) as(by sitePerson) context.Context {
	return core.WithOrganizations(asAccount(by.id), rg.book)
}

func orgOf(t *testing.T, rr *httptest.ResponseRecorder) any {
	t.Helper()
	return dataOf(t, rr)[core.ContentOrgKey]
}

func TestContentRows_ColleaguesReadOneOrganizationsRows(t *testing.T) {
	forOrganizations(t, func(t *testing.T, rg organizationRig) {
		fx := rg.fx
		annes, bens, cids := rg.add(rg.ann, "ann"), rg.add(rg.ben, "ben"), rg.add(rg.cid, "cid")
		// A row with no organization is nobody's, a person in none included.
		loose := createdID(t, fx.create(t, "org_cases", map[string]any{"title": "loose"}))
		ours := []string{annes, bens}
		reply := createdID(t, fx.create(t, "org_replies", map[string]any{"title": "on ann's", "case": annes}))
		createdID(t, fx.create(t, "org_replies", map[string]any{"title": "on cid's", "case": cids}))
		board := createdID(t, fx.create(t, "org_boards", map[string]any{"title": "b", "cover": annes}))
		require.Equal(t, http.StatusNoContent, fx.at(t, fx.ctx, http.MethodPut, "org_boards", board, "/relations/cases",
			map[string]string{"field": "cases"}, map[string]any{"ids": []string{annes, bens, cids, loose}}, fx.content.SetRelations).Code)

		for _, sort := range []string{"", "?sort=created_at", "?sort=-created_at"} {
			// Each list is asked twice, so the second is the cached one.
			for range 2 {
				assert.ElementsMatch(t, ours, listedIDs(t, rg.get(rg.ann, "org_cases"+sort)), sort)
				assert.ElementsMatch(t, ours, listedIDs(t, rg.get(rg.ben, "org_cases"+sort)), sort)
				assert.Equal(t, []string{cids}, listedIDs(t, rg.get(rg.cid, "org_cases"+sort)), sort)
				assert.Empty(t, listedIDs(t, rg.get(rg.dan, "org_cases"+sort)), sort)
			}
			assert.ElementsMatch(t, ours, cursorIDs(t, rg.get(rg.ben, "org_cases/cursor"+sort)), sort)
			assert.Empty(t, cursorIDs(t, rg.get(rg.dan, "org_cases/cursor"+sort)), sort)
		}
		assert.Equal(t, []string{reply}, listedIDs(t, rg.get(rg.ben, "org_replies")), "a reply is read through the organization's case")
		assert.Empty(t, listedIDs(t, rg.get(rg.dan, "org_replies")))

		for _, id := range ours {
			assert.Equal(t, http.StatusOK, rg.get(rg.ben, "org_cases/"+id).Code)
			assert.Equal(t, http.StatusNotFound, rg.get(rg.cid, "org_cases/"+id).Code)
			assert.Equal(t, http.StatusNotFound, rg.get(rg.dan, "org_cases/"+id).Code)
		}
		assert.Equal(t, http.StatusNotFound, rg.get(rg.dan, "org_cases/"+loose).Code)

		cover := func(by sitePerson) any { return dataOf(t, rg.get(by, "org_boards/"+board+"?populate=cover"))["cover"] }
		assert.NotNil(t, cover(rg.ben))
		assert.Nil(t, cover(rg.cid))
		assert.Nil(t, cover(rg.dan))
		for by, want := range map[sitePerson]int{rg.ben: 2, rg.cid: 1, rg.dan: 0} {
			var related struct {
				Total int `json:"total"`
			}
			require.NoError(t, json.Unmarshal(rg.get(by, "org_boards/"+board+"/relations/cases").Body.Bytes(), &related))
			assert.Equal(t, want, related.Total, "the total counts rows the caller cannot see")
			rr := fx.aggregate(t, rg.as(by), "org_cases", "")
			assert.Contains(t, rr.Body.String(), `"count":`+string(rune('0'+want)), rr.Body.String())
		}
		for _, path := range []string{"cover.title", "cases.title"} {
			query := "org_boards?filters[" + path + "]=ann"
			assert.Equal(t, []string{board}, listedIDs(t, rg.get(rg.ben, query)), path)
			assert.Empty(t, listedIDs(t, rg.get(rg.cid, query)), path)
			assert.Empty(t, listedIDs(t, rg.get(rg.dan, query)), path)
		}

		// A colleague writes the row too, and a link reaches no further.
		assert.Equal(t, http.StatusOK, rg.call(rg.ben.token, http.MethodPut, "org_cases/"+annes, `{"data":{"title":"by ben"}}`).Code)
		assert.Equal(t, http.StatusNotFound, rg.call(rg.cid.token, http.MethodPut, "org_cases/"+annes, `{"data":{"title":"by cid"}}`).Code)
		link := func(by sitePerson, id string) int {
			return rg.call(by.token, http.MethodPost, "org_boards", `{"data":{"title":"x","cover":"`+id+`"}}`).Code
		}
		assert.Equal(t, http.StatusCreated, link(rg.ben, annes))
		assert.Equal(t, http.StatusUnprocessableEntity, link(rg.cid, annes))
		assert.Equal(t, http.StatusUnprocessableEntity, link(rg.dan, loose))
		assert.Equal(t, http.StatusNotFound, rg.call(rg.cid.token, http.MethodDelete, "org_cases/"+annes, "").Code)
		assert.Equal(t, http.StatusNoContent, rg.call(rg.ben.token, http.MethodDelete, "org_cases/"+annes, "").Code)
	})
}

// A type that keeps an organization and no owner is as private as one that
// keeps both, so an anonymous reader is served neither.
func TestContentRows_DeliveryServesNoOrganizationsType(t *testing.T) {
	forOrganizations(t, func(t *testing.T, rg organizationRig) {
		fx := rg.fx
		fx.content.perms = fakeProvider{ownerRules{}}
		file := createdID(t, fx.send(t, rg.as(rg.ann), http.MethodPost, "/api/v1/content/org_files", map[string]string{"schema": "org_files"},
			map[string]any{"data": map[string]any{"title": "ours"}}, fx.content.Create))
		notice := createdID(t, fx.create(t, "org_notices", map[string]any{"title": "n", "file": file}))
		get := func(schema, id string, serve func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
			return fx.send(t, tenant.WithID(context.Background(), "t1"), http.MethodGet, "/api/v1/delivery/"+schema,
				map[string]string{"schema": schema, "id": id}, nil, serve)
		}
		assert.Equal(t, http.StatusNotFound, get("org_files", "", fx.content.DeliveryList).Code)
		assert.Equal(t, http.StatusNotFound, get("org_files", file, fx.content.DeliveryGet).Code)
		rr := get("org_notices", notice, fx.content.DeliveryGet)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.NotContains(t, rr.Body.String(), file, "the link names an organization's row")
	})
}

func TestContentRows_ARemovedContactReadsNothingOnTheNextRequest(t *testing.T) {
	forOrganizations(t, func(t *testing.T, rg organizationRig) {
		id := rg.add(rg.ann, "ann")
		for range 2 {
			require.Equal(t, []string{id}, listedIDs(t, rg.get(rg.ben, "org_cases")))
			require.Equal(t, http.StatusOK, rg.get(rg.ben, "org_cases/"+id).Code)
		}
		rg.book.put(rg.ben.id, uuid.Nil)
		assert.Empty(t, listedIDs(t, rg.get(rg.ben, "org_cases")))
		assert.Empty(t, cursorIDs(t, rg.get(rg.ben, "org_cases/cursor")))
		assert.Equal(t, http.StatusNotFound, rg.get(rg.ben, "org_cases/"+id).Code)
		assert.Equal(t, []string{id}, listedIDs(t, rg.get(rg.ann, "org_cases")), "a colleague keeps the rows")
		rg.book.put(rg.ben.id, rg.globex)
		assert.Empty(t, listedIDs(t, rg.get(rg.ben, "org_cases")), "a person moved to another organization")

		rg.book.fail(errors.New("connection refused"))
		for _, path := range []string{"org_cases", "org_cases/cursor", "org_cases/" + id} {
			rr := rg.get(rg.ann, path)
			assert.Equal(t, http.StatusServiceUnavailable, rr.Code, path)
			assert.NotContains(t, rr.Body.String(), "connection refused")
		}
		assert.Equal(t, http.StatusServiceUnavailable, rg.call(rg.ann.token, http.MethodPost, "org_cases", `{"data":{"title":"x"}}`).Code)
	})
}

func TestContentRows_NewRowKeepsItsMakersOrganization(t *testing.T) {
	forOrganizations(t, func(t *testing.T, rg organizationRig) {
		fx := rg.fx
		schema := map[string]string{"schema": "org_cases"}
		id := rg.add(rg.ann, "ann")
		assert.Equal(t, rg.acme.String(), orgOf(t, fx.get(t, "org_cases", id)))
		assert.Equal(t, rg.ann.id, dataOf(t, fx.get(t, "org_cases", id))["_owner"])

		bulk := map[string]any{"items": []any{map[string]any{"title": "one"}, map[string]any{"title": "two"}}}
		rr := fx.send(t, rg.as(rg.cid), http.MethodPost, "/api/v1/content/org_cases/bulk", schema, bulk, fx.content.BulkCreate)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		assert.Len(t, listedIDs(t, rg.get(rg.cid, "org_cases")), 2)

		// Under a rule that names the organization alone, a person in none
		// could not read what they made. Under one that names the owner they
		// can, and the row keeps no organization.
		assert.Equal(t, http.StatusForbidden, rg.call(rg.dan.token, http.MethodPost, "org_cases", `{"data":{"title":"dan"}}`).Code)
		fx.content.perms = fakeProvider{ownerRules{scopes: map[string]core.RowScope{"org_cases": {Own: true, Org: true}}}}
		rr = fx.send(t, rg.as(rg.dan), http.MethodPost, "/api/v1/content/org_cases", schema, map[string]any{"data": map[string]any{"title": "dan"}}, fx.content.Create)
		dans := createdID(t, rr)
		assert.Nil(t, orgOf(t, rr))
		assert.Equal(t, []string{dans}, fx.list(t, rg.as(rg.dan), "org_cases", ""))
		assert.NotContains(t, fx.list(t, rg.as(rg.ben), "org_cases", ""), dans)

		// A row outlives its owner's account, and the organization keeps it.
		_, err := fx.pool.Exec(fx.ctx, "UPDATE "+domain.TableName("org_cases")+" SET _owner = NULL WHERE id = $1", uuid.MustParse(id))
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, rg.get(rg.ben, "org_cases/"+id).Code)

		// Under a rule that opens every row the reach needs no organization,
		// and the stamp still does. A row stored without it would stay out of
		// its colleagues' reach.
		fx.content.perms = fakeProvider{ownerRules{}}
		rg.book.fail(errors.New("connection refused"))
		total := len(fx.list(t, fx.ctx, "org_cases", ""))
		one := map[string]any{"data": map[string]any{"title": "x"}}
		assert.Equal(t, http.StatusServiceUnavailable, fx.send(t, rg.as(rg.ann), http.MethodPost, "/api/v1/content/org_cases", schema, one, fx.content.Create).Code)
		assert.Equal(t, http.StatusServiceUnavailable, fx.send(t, rg.as(rg.ann), http.MethodPost, "/api/v1/content/org_cases/bulk", schema, bulk, fx.content.BulkCreate).Code)
		assert.Len(t, fx.list(t, fx.ctx, "org_cases", ""), total)

		// A write no request made stamps none, whatever its data says.
		item, err := fx.content.store.Insert(asAccount(rg.ann.id), "org_cases", map[string]any{"title": "job", "_org": rg.acme.String()})
		require.NoError(t, err)
		assert.Nil(t, item.Data["_org"])
	})
}

func TestContentRows_OrganizationInABodyIsRefused(t *testing.T) {
	forOrganizations(t, func(t *testing.T, rg organizationRig) {
		fx := rg.fx
		schema := map[string]string{"schema": "org_cases"}
		id := rg.add(rg.ann, "ann")
		row := map[string]any{"title": "planted", "_org": rg.globex.String()}
		for _, ctx := range []context.Context{rg.as(rg.ann), fx.ctx} {
			for name, rr := range map[string]*httptest.ResponseRecorder{
				"create": fx.send(t, ctx, http.MethodPost, "/api/v1/content/org_cases", schema, map[string]any{"data": row}, fx.content.Create),
				"bulk": fx.send(t, ctx, http.MethodPost, "/api/v1/content/org_cases/bulk", schema,
					map[string]any{"items": []any{map[string]any{"title": "fine"}, row}}, fx.content.BulkCreate),
				"update": fx.at(t, ctx, http.MethodPut, "org_cases", id, "", nil, map[string]any{"data": row}, fx.content.Update),
				"empty":  fx.at(t, ctx, http.MethodPut, "org_cases", id, "", nil, map[string]any{"data": map[string]any{"_org": nil}}, fx.content.Update),
			} {
				assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, "%s: %s", name, rr.Body.String())
				assert.Contains(t, rr.Body.String(), `"field":"_org"`, name)
			}
		}
		assert.Equal(t, []string{id}, fx.list(t, fx.ctx, "org_cases", ""), "a refused write stored a row")
		assert.Equal(t, rg.acme.String(), orgOf(t, fx.get(t, "org_cases", id)))

		// The row a client read goes back as it came, stamps included.
		read := dataOf(t, rg.get(rg.ben, "org_cases/"+id+"?fields=title,_owner,_org"))
		require.Equal(t, rg.acme.String(), read["_org"])
		read["title"] = "sent back"
		rr := fx.at(t, rg.as(rg.ben), http.MethodPut, "org_cases", id, "", nil, map[string]any{"data": read}, fx.content.Update)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, "sent back", dataOf(t, rr)["title"])
		assert.Equal(t, rg.acme.String(), orgOf(t, rr), "an update keeps the organization")
	})
}

// A restore takes the row back to what it said, never to whom it belonged.
func TestContentRows_RestoreKeepsTheOrganization(t *testing.T) {
	forOrganizations(t, func(t *testing.T, rg organizationRig) {
		fx := rg.fx
		fx.content.revisions = &revisionProvider{s: &memRevisions{}}
		id := rg.add(rg.ann, "first")
		change := map[string]any{"data": map[string]any{"title": "second"}}
		require.Equal(t, http.StatusOK, fx.at(t, rg.as(rg.ann), http.MethodPut, "org_cases", id, "", nil, change, fx.content.Update).Code)
		_, err := fx.pool.Exec(fx.ctx, "UPDATE "+domain.TableName("org_cases")+" SET _org = $1 WHERE id = $2", rg.globex, uuid.MustParse(id))
		require.NoError(t, err)
		revs, err := fx.content.revisions.RecordRevisionStore().ListRecordRevisions(fx.ctx, "org_cases", uuid.MustParse(id))
		require.NoError(t, err)
		require.Len(t, revs, 1)
		rev := map[string]string{"rev_id": revs[0].ID.String()}
		restore := func(by sitePerson) *httptest.ResponseRecorder {
			return fx.at(t, rg.as(by), http.MethodPut, "org_cases", id, "/revisions/x/restore", rev, nil, fx.content.RestoreRevision)
		}
		fx.content.hooks.RegisterDynamic("org_cases", hooks.BeforeUpdate, func(_ context.Context, ev hooks.Event) error {
			assert.NotContains(t, ev.Data, "_org", "a subscriber is told the restore moves the row")
			assert.NotContains(t, ev.Data, "_owner")
			return nil
		})
		assert.Equal(t, http.StatusNotFound, restore(rg.ann).Code)
		rr := restore(rg.cid)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, "first", dataOf(t, rr)["title"])
		assert.Equal(t, rg.globex.String(), orgOf(t, rr))
	})
}

func TestContentRows_StreamFollowsTheOrganization(t *testing.T) {
	forOrganizations(t, func(t *testing.T, rg organizationRig) {
		fx := rg.fx
		var deleted []map[string]any
		fx.content.hooks.RegisterDynamic("org_cases", hooks.AfterDelete, func(_ context.Context, ev hooks.Event) error {
			deleted = append(deleted, ev.Data)
			return nil
		})
		create := func(by sitePerson, title string) string {
			t.Helper()
			return createdID(t, fx.send(t, rg.as(by), http.MethodPost, "/api/v1/content/org_cases", map[string]string{"schema": "org_cases"},
				map[string]any{"data": map[string]any{"title": title}}, fx.content.Create))
		}
		bens, cids := openStreamAs(t, fx.content, rg.as(rg.ben), "org_cases"), openStreamAs(t, fx.content, rg.as(rg.cid), "org_cases")
		titles := func(w *tenantStreamWriter) []any {
			var out []any
			for _, ev := range w.events(t) {
				out = append(out, ev["data"].(map[string]any)["title"])
			}
			return out
		}
		arrives := func(w *tenantStreamWriter, want ...any) {
			t.Helper()
			require.Eventually(t, func() bool { return len(titles(w)) >= len(want) }, 5*time.Second, 10*time.Millisecond, "%v", want)
			assert.Equal(t, want, titles(w))
		}

		create(rg.cid, "cid's")
		id := create(rg.ann, "ann's")
		require.Equal(t, http.StatusNoContent, fx.at(t, rg.as(rg.ann), http.MethodDelete, "org_cases", id, "", nil, nil, fx.content.Delete).Code)
		arrives(bens, "ann's", "ann's")
		arrives(cids, "cid's")
		require.Len(t, deleted, 1)
		assert.Equal(t, rg.acme.String(), deleted[0]["_org"], "a delete event carries the organization the row had")

		// The stream stays open while ben moves, and follows him.
		rg.book.put(rg.ben.id, rg.globex)
		create(rg.ann, "after he left")
		create(rg.cid, "where he went")
		arrives(bens, "ann's", "ann's", "where he went")
	})
}
