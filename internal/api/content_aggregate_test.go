package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

func init() {
	contentDefaultSchemas["counted"] = []string{`{
		"name": "ct_jobs",
		"display_name": "Jobs",
		"with_draft_publish": true,
		"with_owner": true,
		"fields": [
			{"name": "title", "field_type": "text"},
			{"name": "state", "field_type": "text", "options": ["open", "done"]},
			{"name": "urgent", "field_type": "boolean"}
		]
	}`, `{
		"name": "ct_steps",
		"display_name": "Steps",
		"with_draft_publish": true,
		"fields": [
			{"name": "title", "field_type": "text"},
			{"name": "state", "field_type": "text", "options": ["open", "done"]},
			{"name": "job", "field_type": "relation", "relation_to": "ct_jobs", "relation_type": "belongs_to"}
		]
	}`}
}

func (fx schemaContentFixture) aggregate(t *testing.T, ctx context.Context, schema, query string) *httptest.ResponseRecorder {
	t.Helper()
	return fx.send(t, ctx, http.MethodGet, "/api/v1/content/"+schema+"/aggregate"+query, map[string]string{"schema": schema}, nil, fx.content.Aggregate)
}

// addJob creates a job owned by account and answers its id.
func (fx schemaContentFixture) addJob(t *testing.T, account string, data map[string]any) string {
	t.Helper()
	return createdID(t, fx.send(t, asAccount(account), http.MethodPost, "/api/v1/content/ct_jobs", map[string]string{"schema": "ct_jobs"},
		map[string]any{"data": data}, fx.content.Create))
}

func assertCounts(t *testing.T, want string, rr *httptest.ResponseRecorder, msg string) {
	t.Helper()
	require.Equal(t, http.StatusOK, rr.Code, "%s: %s", msg, rr.Body.String())
	assert.JSONEq(t, want, rr.Body.String(), msg)
}

// A caller who reaches some rows learns nothing of the others from a count:
// neither how many there are nor which values they hold.
func TestContentRows_CountsHoldOnlyWhatTheCallerReaches(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"counted"}, func(t *testing.T, fx schemaContentFixture) {
		fx.content.perms = fakeProvider{ownerRules{scopes: map[string]core.RowScope{
			"ct_jobs":  {Own: true},
			"ct_steps": {Parent: "job"},
		}}}
		jobA := fx.addJob(t, ownerA, map[string]any{"title": "a", "state": "open", "urgent": true})
		jobB := fx.addJob(t, ownerB, map[string]any{"title": "b", "state": "open", "urgent": true})
		fx.addJob(t, ownerB, map[string]any{"title": "b2", "state": "done"})
		createdID(t, fx.create(t, "ct_steps", map[string]any{"title": "a", "state": "open", "job": jobA}))
		createdID(t, fx.create(t, "ct_steps", map[string]any{"title": "b", "state": "open", "job": jobB}))
		createdID(t, fx.create(t, "ct_steps", map[string]any{"title": "b", "state": "done", "job": jobB}))

		asA := asAccount(ownerA)
		admin := context.WithValue(fx.ctx, auth.ClaimsKey, &auth.Claims{UserID: ownerA, Roles: []string{"admin"}})
		for _, tc := range []struct {
			name, schema, query, want string
			ctx                       context.Context
		}{
			{"own, whole", "ct_jobs", "", `{"count":1,"groups":[],"more":false}`, asA},
			{"own, by state", "ct_jobs", "?group_by=state", `{"count":1,"groups":[{"value":"open","count":1}],"more":false}`, asA},
			{"own, by a boolean", "ct_jobs", "?group_by=urgent", `{"count":1,"groups":[{"value":true,"count":1}],"more":false}`, asA},
			{"own, another's value", "ct_jobs", "?filters[title]=b&group_by=state", `{"count":0,"groups":[],"more":false}`, asA},
			{"parent, whole", "ct_steps", "", `{"count":1,"groups":[],"more":false}`, asA},
			{"parent, by state", "ct_steps", "?group_by=state", `{"count":1,"groups":[{"value":"open","count":1}],"more":false}`, asA},
			{"parent, by relation", "ct_steps", "?group_by=job", `{"count":1,"groups":[{"value":"` + jobA + `","count":1}],"more":false}`, asA},
			{"a key, which owns nothing", "ct_jobs", "?group_by=state", `{"count":0,"groups":[],"more":false}`, asKey("content:read")},
			{"another tenant", "ct_jobs", "?group_by=state", `{"count":0,"groups":[],"more":false}`, tenant.WithID(asA, "t2")},
			{"an admin of another tenant", "ct_jobs", "?group_by=state", `{"count":0,"groups":[],"more":false}`, tenant.WithID(admin, "t2")},
			{"an admin", "ct_jobs", "?group_by=state",
				`{"count":3,"groups":[{"value":"open","count":2},{"value":"done","count":1}],"more":false}`, admin},
			{"a super admin", "ct_steps", "?group_by=state",
				`{"count":3,"groups":[{"value":"open","count":2},{"value":"done","count":1}],"more":false}`, fx.ctx},
		} {
			assertCounts(t, tc.want, fx.aggregate(t, tc.ctx, tc.schema, tc.query), tc.name)
		}
	})
}

func TestContentHandler_AggregateRefusesWhatTheListRefuses(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"counted"}, func(t *testing.T, fx schemaContentFixture) {
		fx.createStatus(t, "ct_jobs", "published", map[string]any{"title": "secret", "state": "open"})
		fx.createStatus(t, "ct_jobs", "draft", map[string]any{"title": "secret", "state": "done"})
		fx.content.perms = fakeProvider{ownerRules{denied: "ct_steps"}}
		reader := asAccount(ownerA)

		for name, tc := range map[string]struct {
			schema, query string
			status        int
		}{
			"a text field with no options": {"ct_jobs", "?group_by=title", http.StatusUnprocessableEntity},
			"a system column":              {"ct_jobs", "?group_by=created_at", http.StatusUnprocessableEntity},
			"no such field":                {"ct_jobs", "?group_by=nothing", http.StatusUnprocessableEntity},
			"an empty group":               {"ct_jobs", "?group_by=", http.StatusBadRequest},
			"two groups":                   {"ct_jobs", "?group_by=state&group_by=urgent", http.StatusBadRequest},
		} {
			rr := fx.aggregate(t, reader, tc.schema, tc.query)
			assert.Equal(t, tc.status, rr.Code, "%s: %s", name, rr.Body.String())
		}

		// Whatever the list refuses, the count refuses with the same status.
		list := func(ctx context.Context, schema, query string) int {
			return fx.send(t, ctx, http.MethodGet, "/api/v1/content/"+schema+query, map[string]string{"schema": schema}, nil, fx.content.List).Code
		}
		for name, tc := range map[string]struct {
			ctx           context.Context
			schema, query string
			status        int
		}{
			"no caller":               {tenant.WithID(context.Background(), "t1"), "ct_jobs", "", http.StatusUnauthorized},
			"a type the rules refuse": {reader, "ct_steps", "", http.StatusForbidden},
			"a key without the scope": {asKey("content:create"), "ct_jobs", "", http.StatusForbidden},
			"no such type":            {fx.ctx, "ct_nothing", "", http.StatusNotFound},
			"an unknown filter":       {reader, "ct_jobs", "?filters[nothing]=x", http.StatusBadRequest},
			"a malformed filter":      {reader, "ct_jobs", "?filters[title=x", http.StatusBadRequest},
		} {
			rr := fx.aggregate(t, tc.ctx, tc.schema, tc.query)
			assert.Equal(t, tc.status, rr.Code, "%s: %s", name, rr.Body.String())
			assert.Equal(t, list(tc.ctx, tc.schema, tc.query), rr.Code, name)
		}

		fx.content.perms = fakeProvider{ownerRules{denied: "ct_jobs"}}
		assert.Equal(t, http.StatusBadRequest, fx.aggregate(t, reader, "ct_steps", "?filters[job.title]=secret").Code,
			"a filter on a related type the caller may not read")

		// A reader counts published entries and may not ask for the others.
		fx.createStatus(t, "ct_steps", "published", map[string]any{"title": "x", "state": "open"})
		fx.createStatus(t, "ct_steps", "draft", map[string]any{"title": "x", "state": "done"})
		fx.content.perms = fakeProvider{editorChecker{}}
		assertCounts(t, `{"count":1,"groups":[{"value":"open","count":1}],"more":false}`,
			fx.aggregate(t, asReader(fx.ctx), "ct_steps", "?group_by=state"), "a reader")
		assert.Equal(t, http.StatusForbidden, fx.aggregate(t, asReader(fx.ctx), "ct_steps", "?filters[_status]=draft").Code)
		assertCounts(t, `{"count":1,"groups":[{"value":"done","count":1}],"more":false}`,
			fx.aggregate(t, asEditor(fx.ctx), "ct_steps", "?filters[_status]=draft&group_by=state"), "an editor")
	})
}

// A group on a hidden field would list every value it holds, so it is refused
// as a filter on one is, by the field's name and by its column.
func TestContentHandler_AggregateOnAHiddenFieldIsRefused(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"counted"}, func(t *testing.T, fx schemaContentFixture) {
		job := createdID(t, fx.create(t, "ct_jobs", map[string]any{"title": "a"}))
		createdID(t, fx.create(t, "ct_steps", map[string]any{"title": "a", "state": "open", "job": job}))
		fx.content.perms = fakeProvider{ruleChecker{
			reads: map[string][]string{"reader": {"ct_steps"}},
			mask:  map[string][]string{"ct_steps": {"job", "title"}},
		}}
		r := keyRouter(fx, map[string]*core.AuthClaims{
			"reader":  {Roles: []string{"reader"}, Scopes: []string{"content.ct_steps:read"}},
			"another": {Roles: []string{"reader"}, Scopes: []string{"content.ct_jobs:read"}},
		})
		for _, query := range []string{"?group_by=job", "?group_by=job_id", "?filters[title]=a", "?filters[job_id]=" + job} {
			rr := call(t, r, http.MethodGet, "reader", "/api/v1/content/ct_steps/aggregate"+query, nil)
			assert.Equal(t, http.StatusForbidden, rr.Code, "%s: %s", query, rr.Body.String())
			assert.NotContains(t, rr.Body.String(), job, query)
		}
		rr := call(t, r, http.MethodGet, "reader", "/api/v1/content/ct_steps/aggregate?group_by=state", nil)
		assertCounts(t, `{"count":1,"groups":[{"value":"open","count":1}],"more":false}`, rr, "a readable field")
		assert.Equal(t, http.StatusForbidden, call(t, r, http.MethodGet, "another", "/api/v1/content/ct_steps/aggregate", nil).Code,
			"a key scoped to another type")
	})
}

func TestOpenAPI_DocumentsTheContentCount(t *testing.T) {
	paths := map[string]openAPIPath{}
	documentContentFamily(paths, nil)
	op := paths["/api/v1/content/{schema}/aggregate"]["get"]
	require.NotNil(t, op)
	names := map[string]bool{}
	for _, p := range op.Parameters {
		names[p.Name] = true
	}
	assert.Equal(t, map[string]bool{"schema": true, "group_by": true, "filters": true}, names)
	for _, status := range []string{"200", "400", "401", "403", "404", "422"} {
		assert.Contains(t, op.Responses, status)
	}
	raw, err := json.Marshal(op.Responses["200"])
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"maxItems":200`)
}
