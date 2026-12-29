package core

// TokenVerifier is implemented by the engine host. It checks a token against
// the engine's signing keys and returns its claims, so a plugin that receives
// a token outside a request header, such as in a WebSocket message, verifies
// it without holding the signing secret. security.VerifyJWT asks it first.
//
// ScopedHost forwards it. Over a host without the role it answers
// ErrHostRoleUnsupported.
type TokenVerifier interface {
	// VerifyToken checks the signature, the expiry, the issuer and the
	// audience. It accepts every token the engine signs for its own routes, a
	// second-factor challenge included, and does not read whether the account
	// has signed out since. The claims leave the token's type and version out,
	// so a caller that admits a session refuses MFAPending and reads the typ
	// and tv claims off the verified token itself.
	VerifyToken(token string) (*AuthClaims, error)
}
