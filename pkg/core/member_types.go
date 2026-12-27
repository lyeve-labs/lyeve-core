package core

import (
	"context"
	"fmt"
	"slices"
	"sync"
)

// MemberTypeSource answers which content types a built site opens to the
// people signed in to it. A type it does not name is refused to every member
// of that site, whatever the access rules say of their role.
//
// A site it does not know has no types, which is an empty list and no error.
// An error is a store that could not answer, and the request that met it is
// answered 503.
type MemberTypeSource interface {
	MemberTypes(ctx context.Context, tenant, site string) ([]string, error)
}

// MemberTypeSourceProvider is an optional interface a plugin implements to
// supply the MemberTypeSource. The runtime reads it from the one running
// plugin that implements it. Without one, or with a nil source, a member
// reaches no content type.
type MemberTypeSourceProvider interface {
	Plugin

	// MemberTypeSource returns the source, or nil to supply none.
	MemberTypeSource() MemberTypeSource
}

type memberTypesKey struct{}

// memberTypes holds a request's source, and the lists it has answered so
// far, so a read that reaches ten types asks for the site's list once.
type memberTypes struct {
	src   MemberTypeSource
	mu    sync.Mutex
	lists map[[2]string][]string
}

// WithMemberTypes returns ctx carrying the source that decides which content
// types a member reaches. The engine sets it where it admits a member token,
// so a member's claims met on any other context reach no type.
func WithMemberTypes(ctx context.Context, src MemberTypeSource) context.Context {
	if src == nil {
		return ctx
	}
	return context.WithValue(ctx, memberTypesKey{}, &memberTypes{src: src, lists: map[[2]string][]string{}})
}

// siteOpensType reports whether the site the member signed in to lists
// schema.
func siteOpensType(ctx context.Context, claims *AuthClaims, schema string) (bool, error) {
	types, _ := ctx.Value(memberTypesKey{}).(*memberTypes)
	tenant, ok := ResolveTenantScope(ctx)
	if types == nil || !ok || tenant == "" {
		return false, nil
	}
	types.mu.Lock()
	defer types.mu.Unlock()
	key := [2]string{tenant, claims.MemberSite}
	list, asked := types.lists[key]
	if !asked {
		var err error
		if list, err = types.src.MemberTypes(ctx, tenant, claims.MemberSite); err != nil {
			// The source's own error is not wrapped. One that reads as not
			// found would be answered as a type with no rows.
			return false, fmt.Errorf("%w: member types: %s", ErrServiceUnavailable, err.Error())
		}
		types.lists[key] = list
	}
	return slices.Contains(list, schema), nil
}
