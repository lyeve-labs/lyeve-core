package core

import (
	"context"
	"fmt"
	"sync"

	"github.com/google/uuid"
)

// ContentOrgKey is the column a content type with WithOrganization keeps its
// row's organization in, and the key a content row and a content event's
// payload carry it under. It holds the organization the person who created the
// row was in then, or null when they were in none. The engine writes it and no
// request body may.
const ContentOrgKey = "_org"

// OrganizationSource answers which organization an account is in. An
// organization groups accounts inside one tenant, and an account is in one at
// most. The access rules open an organization's rows to every account in it,
// so writing a membership grants access.
//
// Both calls act in the tenant on ctx, read with TenantIDFromCtx, and answer
// ErrTenantRequired when it names none. The tenant is never an argument, so a
// caller cannot reach an organization of another one.
type OrganizationSource interface {
	// OrganizationOf returns the organization of user, or uuid.Nil and no
	// error when they are in none. The engine asks at most once a
	// request and keeps no answer past it, so an account taken out of its
	// organization loses the rows on the next request. An error is a store
	// that could not answer, and the request that met it is answered 503.
	OrganizationOf(ctx context.Context, user uuid.UUID) (uuid.UUID, error)

	// Join puts user in org, for actor, the account that granted it.
	Join(ctx context.Context, org, user, actor uuid.UUID) error
}

// OrganizationSourceProvider is implemented by the plugin that stores
// organizations. The engine host implements it as well, so a plugin that adds
// an account to an organization type-asserts its host to it and asks at the
// time of the call. ScopedHost answers it for a plugin granted
// CapMemberSession and returns nil to any other.
//
// Nil means nothing stores organizations: no account is in one, and no row is
// reached through one.
type OrganizationSourceProvider interface {
	OrganizationSource() OrganizationSource
}

type organizationsKey struct{}

// organizations holds a request's provider, and the answers it has given so
// far, so a read that reaches ten types asks once.
type organizations struct {
	from    OrganizationSourceProvider
	mu      sync.Mutex
	answers map[organizationMember]uuid.UUID
}

type organizationMember struct {
	tenant string
	person uuid.UUID
}

// WithOrganizations returns ctx carrying the provider that answers the
// caller's organization. The engine sets it on every request. On any other
// context nobody is in an organization.
func WithOrganizations(ctx context.Context, from OrganizationSourceProvider) context.Context {
	if from == nil {
		return ctx
	}
	return context.WithValue(ctx, organizationsKey{}, &organizations{from: from, answers: map[organizationMember]uuid.UUID{}})
}

// RereadOrganizations returns ctx with the answers given on it forgotten. A
// request that stays open, such as a change stream, asks again through it
// before each thing it sends.
func RereadOrganizations(ctx context.Context) context.Context {
	if orgs, ok := ctx.Value(organizationsKey{}).(*organizations); ok {
		return WithOrganizations(ctx, orgs.from)
	}
	return ctx
}

// OrganizationOf returns the organization of the person behind claims in the
// tenant on ctx. It is uuid.Nil for a caller with no person, an API key
// included, and for a person in none.
func OrganizationOf(ctx context.Context, claims *AuthClaims) (uuid.UUID, error) {
	person, known := claims.PersonID()
	orgs, _ := ctx.Value(organizationsKey{}).(*organizations)
	tenant := TenantIDFromCtx(ctx)
	if !known || orgs == nil || tenant == "" {
		return uuid.Nil, nil
	}
	orgs.mu.Lock()
	defer orgs.mu.Unlock()
	key := organizationMember{tenant: tenant, person: person}
	if org, asked := orgs.answers[key]; asked {
		return org, nil
	}
	src := orgs.from.OrganizationSource()
	if src == nil {
		return uuid.Nil, nil
	}
	org, err := src.OrganizationOf(ctx, person)
	if err != nil {
		// The source's own error is not wrapped. One that reads as not found
		// would be answered as a type with no rows.
		return uuid.Nil, fmt.Errorf("%w: organization: %s", ErrServiceUnavailable, err.Error())
	}
	orgs.answers[key] = org
	return org, nil
}
