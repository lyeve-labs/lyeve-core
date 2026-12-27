package core

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// siteTypes lists the types of each tenant's sites, and counts the questions
// it is asked.
type siteTypes struct {
	lists map[[2]string][]string
	err   error
	asked int
}

func (s *siteTypes) MemberTypes(_ context.Context, tenant, site string) ([]string, error) {
	s.asked++
	return s.lists[[2]string{tenant, site}], s.err
}

func TestAuthorizeContent_AMemberReachesOnlyTheTypesTheirSiteLists(t *testing.T) {
	src := func() *siteTypes {
		return &siteTypes{lists: map[[2]string][]string{
			{"acme", "site-1"}:  {"spaces", "comments"},
			{"acme", "site-2"}:  {"notes"},
			{"other", "site-1"}: {"notes"},
		}}
	}
	member := func(site string) *AuthClaims {
		return &AuthClaims{UserID: uuid.NewString(), Roles: []string{RoleSiteMember}, TenantID: "acme", MemberSite: site}
	}
	acme := WithTenantID(context.Background(), "acme")
	for name, tc := range map[string]struct {
		ctx    context.Context
		claims *AuthClaims
		schema string
		want   error
	}{
		"listed":                    {WithMemberTypes(acme, src()), member("site-1"), "spaces", nil},
		"not listed":                {WithMemberTypes(acme, src()), member("site-1"), "pages", ErrSchemaNotAllowed},
		"listed by another site":    {WithMemberTypes(acme, src()), member("site-1"), "notes", ErrSchemaNotAllowed},
		"an unknown site":           {WithMemberTypes(acme, src()), member("site-9"), "spaces", ErrSchemaNotAllowed},
		"no source":                 {acme, member("site-1"), "spaces", ErrSchemaNotAllowed},
		"a nil source":              {WithMemberTypes(acme, nil), member("site-1"), "spaces", ErrSchemaNotAllowed},
		"no tenant":                 {WithMemberTypes(context.Background(), src()), &AuthClaims{Roles: []string{RoleSiteMember}, MemberSite: "site-1"}, "spaces", ErrSchemaNotAllowed},
		"staff, asked of no source": {acme, &AuthClaims{UserID: uuid.NewString(), Roles: []string{"editor"}}, "spaces", nil},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := AuthorizeContentRows(tc.ctx, rowRules{}, ownedTypes, tc.claims, tc.schema, ActionRead)
			if tc.want == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.want)
			require.ErrorIs(t, AuthorizeContent(tc.ctx, rowRules{}, tc.claims, tc.schema, ActionRead), tc.want)
		})
	}

	t.Run("one question for a request", func(t *testing.T) {
		s := src()
		ctx := WithMemberTypes(acme, s)
		for _, schema := range []string{"spaces", "comments", "notes", "spaces"} {
			_, _ = AuthorizeContentRows(ctx, rowRules{}, ownedTypes, member("site-1"), schema, ActionRead)
		}
		assert.Equal(t, 1, s.asked)
	})

	// The parent of a listed type opens no row of it unless it is listed too.
	t.Run("a parent type", func(t *testing.T) {
		rules := rowRules{scopes: map[string]RowScope{"comments": {Parent: "note"}, "notes": {All: true}}}
		ctx := WithMemberTypes(acme, src())
		reach, err := AuthorizeContentRows(ctx, rules, ownedTypes, member("site-1"), "comments", ActionRead)
		require.NoError(t, err)
		assert.Equal(t, RowReach{}, reach)
	})
}

// A source that cannot answer is an outage, whatever kind of error it gives.
func TestAuthorizeContent_AMemberTypeSourceFailureIsUnavailable(t *testing.T) {
	claims := &AuthClaims{UserID: uuid.NewString(), Roles: []string{RoleSiteMember}, MemberSite: "site-1"}
	for _, cause := range []error{errors.New("connection refused"), ErrNotFound, ErrSchemaNotAllowed} {
		ctx := WithMemberTypes(WithTenantID(context.Background(), "acme"), &siteTypes{err: cause})
		_, err := AuthorizeContentRows(ctx, rowRules{}, ownedTypes, claims, "spaces", ActionRead)
		require.ErrorIs(t, err, ErrServiceUnavailable)
		require.NotErrorIs(t, err, cause)
		require.ErrorContains(t, err, cause.Error())
	}
}
