package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

const msgMemberTokenRefused = "a site member's token is not accepted here"

// EngineMemberRoutes are the engine's own routes that take a site member's
// token. Every other content route stays closed to members: bulk create,
// aggregate, the stream, revisions, publishing and writes to relations.
var EngineMemberRoutes = []string{
	"GET /api/v1/content/{schema}",
	"GET /api/v1/content/{schema}/cursor",
	"GET /api/v1/content/{schema}/{id}",
	"GET /api/v1/content/{schema}/{id}/relations/{field}",
	"POST /api/v1/content/{schema}",
	"PUT /api/v1/content/{schema}/{id}",
	"DELETE /api/v1/content/{schema}/{id}",
}

// memberRouteKeys are the routes that take a member's token: the engine's own
// and every declared one. A declaration outside the authenticated group of
// the content API is an error, because no check of a caller runs there. So is
// one on a route the engine serves, whose handler would answer in its place.
func memberRouteKeys(sets []plugin.PluginRoutes) (map[string]bool, error) {
	keys := map[string]bool{}
	for _, key := range EngineMemberRoutes {
		keys[key] = true
	}
	owned := engineOwnedRoutes("/api/v1")
	for _, set := range sets {
		for _, rd := range set.Routes {
			if !rd.Members {
				continue
			}
			if rd.Group != plugin.GroupAuth || !strings.HasPrefix(rd.Pattern, "/api/v1/") {
				return nil, fmt.Errorf("%s: route %s %s declares Members, which only a %q route under /api/v1 may",
					set.Name, rd.Method, rd.Pattern, plugin.GroupAuth)
			}
			if _, taken := owned[grantKey(rd.Method, normalizeRoutePattern(rd.Pattern))]; taken {
				return nil, fmt.Errorf("%s: route %s %s declares Members, and the engine serves that route itself",
					set.Name, rd.Method, rd.Pattern)
			}
			keys[grantKey(rd.Method, rd.Pattern)] = true
		}
	}
	return keys, nil
}

// memberAuth admits a site member's token on the routes takes names, and
// answers it 401 on every other one. An admitted member's claims go where
// jwtAuth puts a session's, so the tenant, the token version and the CSRF
// check treat the two alike.
//
// A token whose account has since been granted a staff role in any tenant is
// refused too. The memberships are read on each request, because a grant is
// written outside the engine and leaves the token version where it was.
//
// Only the Authorization header is read. The site's server holds the token,
// so one in a session cookie is no credential.
func memberAuth(secrets []string, takes func(*http.Request) bool, types core.MemberTypeSource, members core.MembershipReader) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := bearerToken(r)
			if token == "" || !auth.NamesMemberAudience(token) {
				next.ServeHTTP(w, r)
				return
			}
			claims, err := auth.ParseMember(secrets, token)
			if err != nil || !takes(r) {
				httpx.ErrorReq(w, r, http.StatusUnauthorized, msgMemberTokenRefused)
				return
			}
			userID, err := uuid.Parse(claims.UserID)
			if err != nil {
				httpx.ErrorReq(w, r, http.StatusUnauthorized, msgMemberTokenRefused)
				return
			}
			staff, err := holdsStaffMembership(r.Context(), members, userID)
			if err != nil {
				httpx.StoreError(w, r, err, "session check unavailable")
				return
			}
			if staff {
				httpx.ErrorReq(w, r, http.StatusUnauthorized, "session invalidated")
				return
			}
			ctx := context.WithValue(r.Context(), auth.ClaimsKey, claims)
			ctx = context.WithValue(ctx, core.ClaimsKey, claims.AuthClaims())
			next.ServeHTTP(w, r.WithContext(core.WithMemberTypes(ctx, types)))
		})
	}
}

// refuseMemberTokens is memberAuth for a router that serves members nothing.
func refuseMemberTokens(next http.Handler) http.Handler {
	return memberAuth(nil, func(*http.Request) bool { return false }, nil, nil)(next)
}

// isMember reports whether the caller is a person signed in to a built site.
func isMember(r *http.Request) bool {
	c := requestClaims(r)
	return c != nil && c.MemberSite != ""
}

// membersOr is a role gate a site member passes. It belongs only on a route
// that takes a member's token, where the access rules judge the member.
func membersOr(gate func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		staff := gate(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isMember(r) {
				next.ServeHTTP(w, r)
				return
			}
			staff.ServeHTTP(w, r)
		})
	}
}
