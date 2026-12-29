package core

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rowRules grants every action except the reads it denies, and answers the
// scope each type is given.
type rowRules struct {
	scopes map[string]RowScope
	denied map[string]bool
	err    error
}

func (r rowRules) Allowed(_ context.Context, _ []string, schema, _ string) (bool, error) {
	return !r.denied[schema], nil
}

func (r rowRules) RowScope(_ context.Context, _ *AuthClaims, schema, _ string) (RowScope, error) {
	return r.scopes[schema], r.err
}

type rowSchemas map[string]*Schema

func (s rowSchemas) GetByName(_ context.Context, name string) (*Schema, error) {
	if sc, ok := s[name]; ok {
		return sc, nil
	}
	return nil, ErrSchemaNotFound
}

func (s rowSchemas) List(context.Context) ([]*Schema, error) { return nil, nil }

type unreadableSchemas struct{ rowSchemas }

func (unreadableSchemas) GetByName(context.Context, string) (*Schema, error) {
	return nil, errors.New("connection refused")
}

// missingSchemas answers an unknown type as a row that does not exist, which
// an engine that stores its definitions in a table does.
type missingSchemas struct{ rowSchemas }

func (missingSchemas) GetByName(context.Context, string) (*Schema, error) {
	return nil, fmt.Errorf("get schema: %w", ErrNotFound)
}

var ownedTypes = rowSchemas{
	"spaces": {Name: "spaces", WithOwner: true},
	"notes": {Name: "notes", WithOwner: true, WithSoftDelete: true, Fields: []SchemaField{
		{Name: "space", FieldType: "relation", RelationTo: "spaces", RelationType: RelBelongsTo},
	}},
	"comments": {Name: "comments", Fields: []SchemaField{
		{Name: "body", FieldType: "text"},
		{Name: "note", FieldType: "relation", RelationTo: "notes"},
		{Name: "tags", FieldType: "relation", RelationTo: "notes", RelationType: RelManyToMany},
	}},
}

func TestContentRowScope_ResolvesTheRowsACallerReaches(t *testing.T) {
	person := uuid.New()
	member := &AuthClaims{UserID: person.String(), Roles: []string{"editor"}}
	key := &AuthClaims{UserID: uuid.NewString(), Roles: []string{"editor"}, IsAPIKey: true}
	own := map[string]RowScope{"notes": {Own: true}, "comments": {Parent: "note"}}
	parent := func(all bool, owner uuid.UUID) *ParentReach {
		return &ParentReach{Schema: "notes", Column: "note_id", SoftDelete: true, All: all, Owner: owner}
	}
	for _, tc := range []struct {
		name    string
		checker PermissionChecker
		claims  *AuthClaims
		schema  string
		action  string
		want    RowReach
	}{
		{"rules with no row scopes keep a type without owners", allowAll{}, member, "comments", ActionRead, RowReach{All: true}},
		{"rules with no row scopes close a type with owners", allowAll{}, member, "notes", ActionRead, RowReach{}},
		{"no rules at all close it too", nil, member, "notes", ActionRead, RowReach{}},
		{"an empty scope reaches nothing", rowRules{}, member, "comments", ActionRead, RowReach{}},
		{"own is the caller's account", rowRules{scopes: own}, member, "notes", ActionUpdate, RowReach{Owner: person}},
		{"own reaches nothing for a key", rowRules{scopes: own}, key, "notes", ActionRead, RowReach{}},
		{"own reaches nothing on a type without owners", rowRules{scopes: map[string]RowScope{"comments": {Own: true}}}, member, "comments", ActionRead, RowReach{}},
		{"an admin is above the rule", rowRules{scopes: own}, &AuthClaims{Roles: []string{RoleAdmin}}, "notes", ActionRead, RowReach{All: true}},
		{"a super admin is above the rule", allowAll{}, &AuthClaims{Roles: []string{RoleSuperAdmin}}, "notes", ActionRead, RowReach{All: true}},
		{"a child is read through its parent", rowRules{scopes: own}, member, "comments", ActionRead, RowReach{Parent: parent(false, person)}},
		{"a parent opens no write", rowRules{scopes: own}, member, "comments", ActionDelete, RowReach{}},
		{"a parent reaches nothing for a key", rowRules{scopes: own}, key, "comments", ActionRead, RowReach{}},
		{"a parent read whole opens every child that has one", rowRules{scopes: map[string]RowScope{"notes": {All: true}, "comments": {Parent: "note"}}}, key, "comments", ActionRead, RowReach{Parent: parent(true, uuid.Nil)}},
		{"a parent the caller may not read opens nothing", rowRules{scopes: map[string]RowScope{"notes": {All: true}, "comments": {Parent: "note"}}, denied: map[string]bool{"notes": true}}, member, "comments", ActionRead, RowReach{}},
		{"a parent's own parent is not followed", rowRules{scopes: map[string]RowScope{"spaces": {All: true}, "notes": {Parent: "space"}, "comments": {Parent: "note"}}}, member, "comments", ActionRead, RowReach{}},
		{"a parent that is no belongs_to opens nothing", rowRules{scopes: map[string]RowScope{"notes": {All: true}, "comments": {Parent: "tags"}}}, member, "comments", ActionRead, RowReach{}},
		{"an unknown type reaches nothing", rowRules{scopes: map[string]RowScope{"ghosts": {All: true}}}, member, "ghosts", ActionRead, RowReach{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.claims == key {
				tc.claims.Scopes = []string{"content:read"}
			}
			got, err := ContentRowScope(context.Background(), tc.checker, ownedTypes, tc.claims, tc.schema, tc.action)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// What cannot be read is an error, never a wider reach.
func TestContentRowScope_FailuresReachNothing(t *testing.T) {
	member := &AuthClaims{UserID: uuid.NewString(), Roles: []string{"editor"}}
	ctx := context.Background()

	reach, err := ContentRowScope(ctx, rowRules{err: errors.New("rule store down")}, ownedTypes, member, "notes", ActionRead)
	require.Error(t, err)
	assert.Zero(t, reach)
	reach, err = ContentRowScope(ctx, allowAll{}, unreadableSchemas{}, member, "comments", ActionRead)
	require.Error(t, err)
	assert.Zero(t, reach)
	reach, err = ContentRowScope(ctx, allowAll{}, missingSchemas{}, member, "ghosts", ActionRead)
	require.NoError(t, err, "a type nobody defined is no failure")
	assert.Zero(t, reach)
	reach, err = ContentRowScope(ctx, allowAll{}, nil, member, "comments", ActionRead)
	require.NoError(t, err)
	assert.Zero(t, reach, "no source of definitions knows no type")
	_, err = ContentRowScope(ctx, allowAll{}, ownedTypes, nil, "comments", ActionRead)
	require.ErrorIs(t, err, ErrNoCaller)
	_, err = AuthorizeContentRows(ctx, rowRules{denied: map[string]bool{"notes": true}}, ownedTypes, member, "notes", ActionRead)
	require.ErrorIs(t, err, ErrPermissionDenied)
}

// A transport that asks only about the type would serve every row of it, so a
// caller held to some of them is refused there.
func TestAuthorizeContent_RefusesACallerHeldToSomeRows(t *testing.T) {
	member := &AuthClaims{UserID: uuid.NewString(), Roles: []string{"editor"}}
	ctx := context.Background()
	rules := rowRules{scopes: map[string]RowScope{"notes": {Own: true}, "comments": {All: true}}}
	require.ErrorIs(t, AuthorizeContent(ctx, rules, member, "notes", ActionRead), ErrPermissionDenied)
	require.NoError(t, AuthorizeContent(ctx, rules, member, "comments", ActionRead))
	require.NoError(t, AuthorizeContent(ctx, rules, &AuthClaims{Roles: []string{RoleAdmin}}, "notes", ActionRead))
	err := AuthorizeContent(ctx, rowRules{err: errors.New("rule store down")}, member, "comments", ActionRead)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrPermissionDenied, "a rule store failure is no refusal")
}

func TestAuthClaims_PersonID(t *testing.T) {
	id := uuid.New()
	for name, tc := range map[string]struct {
		claims *AuthClaims
		want   uuid.UUID
	}{
		"a session":         {&AuthClaims{UserID: id.String()}, id},
		"an API key":        {&AuthClaims{UserID: id.String(), IsAPIKey: true}, uuid.Nil},
		"a key by its id":   {&AuthClaims{UserID: id.String(), APIKeyID: "key_1"}, uuid.Nil},
		"no caller":         {nil, uuid.Nil},
		"a subject no UUID": {&AuthClaims{UserID: "service"}, uuid.Nil},
		"the nil UUID":      {&AuthClaims{UserID: uuid.Nil.String()}, uuid.Nil},
	} {
		got, ok := tc.claims.PersonID()
		assert.Equal(t, tc.want, got, name)
		assert.Equal(t, tc.want != uuid.Nil, ok, name)
	}
}

// Rules that know nothing of rows cannot vouch for a type whose rows have
// owners, so a transport that asks only about the type is refused it.
func TestAuthorizeContent_RulesWithNoRowScopesCloseATypeWithOwners(t *testing.T) {
	member := &AuthClaims{UserID: uuid.NewString(), Roles: []string{"editor"}}
	ctx := context.Background()
	t.Cleanup(RegisterContentDefinitions(ownedTypes))

	require.ErrorIs(t, AuthorizeContent(ctx, allowAll{}, member, "notes", ActionRead), ErrPermissionDenied)
	require.NoError(t, AuthorizeContent(ctx, allowAll{}, member, "comments", ActionRead))
	require.NoError(t, AuthorizeContent(ctx, allowAll{}, member, "ghosts", ActionRead), "a type nobody defined has no owners")
	require.NoError(t, AuthorizeContent(ctx, allowAll{}, &AuthClaims{Roles: []string{RoleAdmin}}, "notes", ActionRead))

	// A second source closes what it says has owners and opens nothing.
	t.Cleanup(RegisterContentDefinitions(missingSchemas{}))
	require.ErrorIs(t, AuthorizeContent(ctx, allowAll{}, member, "notes", ActionRead), ErrPermissionDenied)
	require.NoError(t, AuthorizeContent(ctx, allowAll{}, member, "ghosts", ActionRead), "a type nobody defined has no owners")

	remove := RegisterContentDefinitions(unreadableSchemas{})
	t.Cleanup(remove)
	err := AuthorizeContent(ctx, allowAll{}, member, "comments", ActionRead)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrPermissionDenied, "a definition that cannot be read is no refusal")
	require.NoError(t, AuthorizeContent(ctx, allowAll{}, &AuthClaims{Roles: []string{RoleSuperAdmin}}, "notes", ActionRead))
	remove()
	require.NoError(t, AuthorizeContent(ctx, allowAll{}, member, "comments", ActionRead), "a removed source is not read")
}
