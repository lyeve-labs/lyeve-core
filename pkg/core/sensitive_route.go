package core

import "context"

// sensitiveRouteKey holds the mark WithSensitiveRoute leaves.
type sensitiveRouteKey struct{}

// WithSensitiveRoute marks ctx as serving a request whose route carries a
// credential in its request or response body. The engine sets it ahead of the
// idempotency slot, for a route that declares RouteDecl.Sensitive and for the
// engine's own credential routes.
func WithSensitiveRoute(ctx context.Context) context.Context {
	return context.WithValue(ctx, sensitiveRouteKey{}, true)
}

// IsSensitiveRoute reports whether the request ctx serves names a route that
// carries a credential. The middleware in the idempotency slot reads it, and
// keeps no body and no header of such a response: a stored one would show a
// secret again that the route shows once.
func IsSensitiveRoute(ctx context.Context) bool {
	marked, _ := ctx.Value(sensitiveRouteKey{}).(bool)
	return marked
}
