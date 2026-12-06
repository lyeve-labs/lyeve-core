package core

import (
	"fmt"
	"time"
)

// A tenant may hold a rate limit of its own. The engine charges each request
// to one per-address bucket: the tenant's own when the request proves its
// tenant and the tenant has a limit, and the global RATE_LIMIT_RPS bucket
// otherwise. A tenant's limit never exceeds the global one: the engine lowers
// a larger rate or burst to the global value where it reads them.
//
// A request proves its tenant by a signed session, a stored token or key, a
// super admin's checked tenant header, or a host the install has rostered.
// Every request first spends a token from its address's global bucket, which
// it gets back once its tenant's own limit admits the request, so a caller
// cannot name a tenant to gain an allowance. A request the tenant's limit
// refuses keeps that token.

// TenantRateLimitResolver answers the limit a tenant set for its own
// requests. address is the client address the engine counts the request
// against. It reports false when the tenant has no limit, when the limit is
// switched off, or when it does not apply to address. It is called on every
// request that names a tenant, so it answers from memory.
type TenantRateLimitResolver interface {
	TenantRateLimit(tenantID, address string) (RouteRateLimit, bool)
}

// TenantRateLimitRefusal is one request a tenant's own limit refused.
type TenantRateLimitRefusal struct {
	TenantID string
	Address  string
	Method   string
	Path     string
	// Limit is the limit that refused the request, after the engine lowered
	// it to the global limit.
	Limit RouteRateLimit
	At    time.Time
}

// TenantRateLimitResolverRegistrar is implemented by the engine host. The
// plugin that stores tenant limits registers its resolver when it activates,
// with the function the engine calls for each request the tenant's limit
// refuses, and again with a nil resolver when it stops. Through ScopedHost a
// registration needs CapTenantRateLimit, and only the plugin that registered
// the resolver may replace or clear it.
//
// refused runs on the request's goroutine before the refusal is written, so
// it records and returns. It may be nil.
type TenantRateLimitResolverRegistrar interface {
	RegisterTenantRateLimitResolver(r TenantRateLimitResolver, refused func(TenantRateLimitRefusal)) error
}

// RegisterTenantRateLimitResolver registers r and refused on host, or clears
// the registration when r is nil. A host that takes no tenant limits answers
// ErrHostRoleUnsupported.
func RegisterTenantRateLimitResolver(host Host, r TenantRateLimitResolver, refused func(TenantRateLimitRefusal)) error {
	reg, ok := host.(TenantRateLimitResolverRegistrar)
	if !ok {
		return fmt.Errorf("RegisterTenantRateLimitResolver: %w: the host takes no %s", ErrHostRoleUnsupported, HostRoleTenantRateLimitResolver)
	}
	return reg.RegisterTenantRateLimitResolver(r, refused)
}
