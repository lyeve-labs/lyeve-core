package core

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// organizationBook keeps one organization for each person of a tenant, and
// counts how often it was asked.
type organizationBook struct {
	of    map[organizationMember]uuid.UUID
	err   error
	asked int
}

// bookOf is a book with one person of tenant acme in org.
func bookOf(person, org uuid.UUID) *organizationBook {
	return &organizationBook{of: map[organizationMember]uuid.UUID{{tenant: "acme", person: person}: org}}
}

func (b *organizationBook) OrganizationSource() OrganizationSource { return b }

func (b *organizationBook) OrganizationOf(ctx context.Context, user uuid.UUID) (uuid.UUID, error) {
	b.asked++
	if b.err != nil {
		return uuid.Nil, b.err
	}
	tenant := TenantIDFromCtx(ctx)
	if tenant == "" {
		return uuid.Nil, ErrTenantRequired
	}
	return b.of[organizationMember{tenant: tenant, person: user}], nil
}

func (b *organizationBook) Join(ctx context.Context, org, user, _ uuid.UUID) error {
	tenant := TenantIDFromCtx(ctx)
	if tenant == "" {
		return ErrTenantRequired
	}
	b.of[organizationMember{tenant: tenant, person: user}] = org
	return nil
}

// noOrganizations is a host on which no running plugin stores organizations.
type noOrganizations struct{}

func (noOrganizations) OrganizationSource() OrganizationSource { return nil }

var sharedTypes = rowSchemas{
	"cases": {Name: "cases", WithOwner: true, WithOrganization: true},
	"notes": {Name: "notes", WithOwner: true},
	"files": {Name: "files", WithOrganization: true},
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
		ctx := WithOrganizations(acme, bookOf(person, org))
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
	book := func() *organizationBook { return bookOf(person, org) }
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

// A plugin that adds an account to an organization acts in the tenant of its
// request and has no way to name another.
func TestOrganizationSource_JoinStaysInTheTenantOfTheRequest(t *testing.T) {
	person, org := uuid.New(), uuid.New()
	caller := &AuthClaims{UserID: person.String(), Roles: []string{"editor"}}
	rules := rowRules{scopes: map[string]RowScope{"cases": {Org: true}}}
	book := &organizationBook{of: map[organizationMember]uuid.UUID{}}
	host := NewScopedHost(&organizationHost{capturingHost: newCapturingHost(), src: book}, "site", CapMemberSession)
	acme, globex := WithTenantID(context.Background(), "acme"), WithTenantID(context.Background(), "globex")
	reach := func(ctx context.Context) RowReach {
		t.Helper()
		got, err := ContentRowScope(WithOrganizations(ctx, host), rules, sharedTypes, caller, "cases", ActionRead)
		require.NoError(t, err)
		return got
	}

	require.NoError(t, host.OrganizationSource().Join(acme, org, person, uuid.New()))
	assert.Equal(t, RowReach{Org: org}, reach(acme))
	assert.Zero(t, reach(globex), "a join in one tenant opened rows of another")

	// Nor does the answer kept for the request, when it turns to another one.
	request := WithOrganizations(acme, host)
	for ctx, want := range map[context.Context]uuid.UUID{request: org, WithTenantID(request, "globex"): uuid.Nil} {
		for range 2 {
			got, err := OrganizationOf(ctx, caller)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		}
	}

	// A session whose tenant the request never resolved is in none.
	unresolved := context.WithValue(context.Background(), ClaimsKey, &AuthClaims{UserID: person.String(), TenantID: "acme"})
	assert.Zero(t, reach(unresolved))
	require.ErrorIs(t, host.OrganizationSource().Join(unresolved, org, person, uuid.New()), ErrTenantRequired)
}

// A definition may name the organization and leave the owner out. Its rows are
// as private, so rules that know nothing of rows are refused it too.
func TestAuthorizeContent_AnOrganizationAloneKeepsATypePrivate(t *testing.T) {
	caller := &AuthClaims{UserID: uuid.NewString(), Roles: []string{"editor"}}
	acme := WithTenantID(context.Background(), "acme")
	t.Cleanup(RegisterContentDefinitions(sharedTypes))

	require.ErrorIs(t, AuthorizeContent(acme, allowAll{}, caller, "files", ActionRead), ErrPermissionDenied)
	reach, err := ContentRowScope(acme, allowAll{}, sharedTypes, caller, "files", ActionRead)
	require.NoError(t, err)
	assert.Zero(t, reach)
	require.NoError(t, AuthorizeContent(acme, allowAll{}, caller, "replies", ActionRead), "a type with neither stays open")
}

// The lookup is a read of a membership, so a request pays for one at most and
// only when a rule asks. An answer never outlives the request it was given on.
func TestContentRowScope_AsksForTheOrganizationOnceARequest(t *testing.T) {
	person, org := uuid.New(), uuid.New()
	caller := &AuthClaims{UserID: person.String(), Roles: []string{"editor"}}
	acme := WithTenantID(context.Background(), "acme")
	book := bookOf(person, org)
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

	delete(book.of, organizationMember{tenant: "acme", person: person})
	assert.Zero(t, read(RereadOrganizations(request), RowScope{Org: true}), "a stream keeps the organization it opened with")
	assert.Zero(t, read(WithOrganizations(acme, book), RowScope{Org: true}), "the next request keeps the last one's answer")
}
