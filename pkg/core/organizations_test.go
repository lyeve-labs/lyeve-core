package core

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// organizationBook answers one organization for each person of tenant acme,
// and counts how often it was asked.
type organizationBook struct {
	of    map[uuid.UUID]uuid.UUID
	err   error
	asked int
}

func (b *organizationBook) OrganizationSource() OrganizationSource { return b }

func (b *organizationBook) OrganizationOf(_ context.Context, tenant string, user uuid.UUID) (uuid.UUID, error) {
	b.asked++
	if b.err != nil {
		return uuid.Nil, b.err
	}
	if tenant != "acme" {
		return uuid.Nil, nil
	}
	return b.of[user], nil
}

func (b *organizationBook) Join(_ context.Context, _ string, org, user, _ uuid.UUID) error {
	b.of[user] = org
	return nil
}

// noOrganizations is a host on which no running plugin stores organizations.
type noOrganizations struct{}

func (noOrganizations) OrganizationSource() OrganizationSource { return nil }

var sharedTypes = rowSchemas{
	"cases": {Name: "cases", WithOwner: true, WithOrganization: true},
	"notes": {Name: "notes", WithOwner: true},
	"replies": {Name: "replies", Fields: []SchemaField{
		{Name: "case", FieldType: "relation", RelationTo: "cases"},
	}},
}

func TestContentRowScope_ReachesTheCallersOrganization(t *testing.T) {
	person, org := uuid.New(), uuid.New()
	caller := &AuthClaims{UserID: person.String(), Roles: []string{"editor"}}
	acme := WithTenantID(context.Background(), "acme")
	scopes := map[string]RowScope{"cases": {Org: true}, "notes": {Org: true}, "replies": {Parent: "case"}}
	resolve := func(rules rowRules, schema, action string) RowReach {
		t.Helper()
		ctx := WithOrganizations(acme, &organizationBook{of: map[uuid.UUID]uuid.UUID{person: org}})
		reach, err := ContentRowScope(ctx, rules, sharedTypes, caller, schema, action)
		require.NoError(t, err)
		return reach
	}

	assert.Equal(t, RowReach{Org: org}, resolve(rowRules{scopes: scopes}, "cases", ActionRead))
	assert.Equal(t, RowReach{Org: org}, resolve(rowRules{scopes: scopes}, "cases", ActionUpdate))
	assert.Equal(t, RowReach{Owner: person, Org: org},
		resolve(rowRules{scopes: map[string]RowScope{"cases": {Own: true, Org: true}}}, "cases", ActionRead))
	assert.Equal(t, RowReach{Parent: &ParentReach{Schema: "cases", Column: "case_id", Org: org}},
		resolve(rowRules{scopes: scopes}, "replies", ActionRead))
	assert.Zero(t, resolve(rowRules{scopes: scopes}, "replies", ActionUpdate), "a parent opens no write")
	assert.Zero(t, resolve(rowRules{scopes: scopes}, "notes", ActionRead), "the type keeps no organization")
}

func TestContentRowScope_OrganizationFailsClosed(t *testing.T) {
	person, org := uuid.New(), uuid.New()
	caller := &AuthClaims{UserID: person.String(), Roles: []string{"editor"}}
	key := &AuthClaims{UserID: person.String(), Roles: []string{"editor"}, IsAPIKey: true, Scopes: []string{"content:read"}}
	acme := WithTenantID(context.Background(), "acme")
	book := func() *organizationBook { return &organizationBook{of: map[uuid.UUID]uuid.UUID{person: org}} }
	rules := rowRules{scopes: map[string]RowScope{"cases": {Org: true}, "replies": {Parent: "case"}}}

	for name, tc := range map[string]struct {
		ctx    context.Context
		claims *AuthClaims
	}{
		"no source on the request":        {acme, caller},
		"nothing wired":                   {WithOrganizations(acme, nil), caller},
		"no plugin stores organizations":  {WithOrganizations(acme, noOrganizations{}), caller},
		"a person in none":                {WithOrganizations(acme, &organizationBook{}), caller},
		"an API key":                      {WithOrganizations(acme, book()), key},
		"a caller with no account":        {WithOrganizations(acme, book()), &AuthClaims{Roles: []string{"editor"}}},
		"an organization of their tenant": {WithOrganizations(WithTenantID(acme, "globex"), book()), caller},
		"no tenant":                       {WithOrganizations(context.Background(), book()), caller},
	} {
		for _, schema := range []string{"cases", "replies"} {
			reach, err := ContentRowScope(tc.ctx, rules, sharedTypes, tc.claims, schema, ActionRead)
			require.NoError(t, err, name)
			assert.Zero(t, reach, "%s reaches rows of %s", name, schema)
		}
	}

	// A source that fails is an outage, whatever its own error says. One that
	// reads as not found would pass for a type with no rows.
	for _, cause := range []error{errors.New("connection refused"), ErrNotFound} {
		for _, schema := range []string{"cases", "replies"} {
			reach, err := ContentRowScope(WithOrganizations(acme, &organizationBook{err: cause}), rules, sharedTypes, caller, schema, ActionRead)
			require.ErrorIs(t, err, ErrServiceUnavailable)
			require.NotErrorIs(t, err, ErrNotFound)
			assert.Zero(t, reach)
		}
	}
}

// The lookup is a read of a membership, so a request pays for one at most and
// only when a rule asks. An answer never outlives the request it was given on.
func TestContentRowScope_AsksForTheOrganizationOnceARequest(t *testing.T) {
	person, org := uuid.New(), uuid.New()
	caller := &AuthClaims{UserID: person.String(), Roles: []string{"editor"}}
	acme := WithTenantID(context.Background(), "acme")
	book := &organizationBook{of: map[uuid.UUID]uuid.UUID{person: org}}
	read := func(ctx context.Context, scope RowScope) RowReach {
		t.Helper()
		reach, err := ContentRowScope(ctx, rowRules{scopes: map[string]RowScope{"cases": scope}}, sharedTypes, caller, "cases", ActionRead)
		require.NoError(t, err)
		return reach
	}

	request := WithOrganizations(acme, book)
	read(request, RowScope{Own: true})
	read(request, RowScope{All: true, Org: true})
	assert.Zero(t, book.asked, "no rule needed the organization")
	for range 3 {
		assert.Equal(t, org, read(request, RowScope{Org: true}).Org)
	}
	assert.Equal(t, 1, book.asked)

	delete(book.of, person)
	assert.Zero(t, read(RereadOrganizations(request), RowScope{Org: true}), "a stream keeps the organization it opened with")
	assert.Zero(t, read(WithOrganizations(acme, book), RowScope{Org: true}), "the next request keeps the last one's answer")
}
