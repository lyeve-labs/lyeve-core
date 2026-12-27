package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/google/uuid"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/i18n"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// errNotAMember reports that the caller holds no membership in the tenant they
// asked to act in, or none that a session may carry. It never reaches the
// client as its own status: answering differently from a wrong password would
// turn login into a probe for which tenants an address belongs to.
var errNotAMember = errors.New("no membership in the requested tenant")

// WithMemberships wires the cross-tenant membership reader a plugin supplied.
// Without it the auth path still works and every session acts in the account's
// home tenant, which is the single-tenant shape of this engine.
func (h *AuthHandler) WithMemberships(m core.MembershipReader) { h.memberships = m }

// resolveActingTenant decides which tenant a new session acts in, and with
// which roles.
//
// One account can hold several tenants, so issuing a token means choosing
// one. The rules, in order:
//
//   - No tenant requested: the account's home tenant, sys_users.tenant_id. A
//     membership for that tenant, if there is one, supplies the roles.
//     Otherwise the roles on the user row do. The home tenant never requires a
//     membership, because identity-provider plugins provision accounts by
//     creating the user row, with no membership.
//   - A tenant requested that is the home tenant: same as above.
//   - Any other tenant: a membership is required, and its roles are the roles
//     for the session. Roles are per membership on purpose, because an editor
//     at one brand and an admin at another is the case this exists for, and
//     carrying the home roles across would silently promote them.
//
// No reader at all is the single-tenant install. Every session then acts at
// home with the roles on its own row, and a request to act anywhere else is
// refused. Nothing is granted that the account row does not already grant.
//
// super_admin is the one exception. It already crosses tenants by header
// through the tenancy middleware, so requiring a membership row here would
// close a door that is open one layer down, and only for the login path.
// It is also the one role a membership never decides: the account row grants
// it or nothing does, whatever a row in any tenant holds.
func (h *AuthHandler) resolveActingTenant(ctx context.Context, user *domain.User, requested string) (string, []string, error) {
	home := user.TenantID

	if requested == "" || requested == home {
		roles := user.Roles
		if h.memberships != nil {
			m, err := h.memberships.Get(ctx, user.ID, home)
			switch {
			case err == nil:
				roles = core.MembershipRoles(m.Roles, user.Roles)
			case errors.Is(err, core.ErrNotFound):
				// Home access does not depend on a membership existing.
			default:
				return "", nil, err
			}
		}
		return home, roles, nil
	}

	// A spelling the engine never issues is no tenant. MySQL and MSSQL match
	// the stored tenant case insensitively, so without this an upper-case
	// slug would resolve the membership of its lower-case twin and be signed
	// into the token as sent.
	if !core.IsValidTenantSlug(requested) {
		return "", nil, errNotAMember
	}

	if hasRole(user.Roles, "super_admin") {
		return requested, user.Roles, nil
	}

	if h.memberships == nil {
		return "", nil, errNotAMember
	}

	m, err := h.memberships.Get(ctx, user.ID, requested)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return "", nil, errNotAMember
		}
		return "", nil, err
	}
	return m.TenantID, core.MembershipRoles(m.Roles, user.Roles), nil
}

// resolveSessionTenant is resolveActingTenant for a caller about to sign a
// session. It also refuses, as a non-member is refused, a session that would
// hold the site member role and nothing else: a session of any role reaches
// every route open to a signed-in caller. It judges the resolved roles, since
// a membership can add a staff role to the account's own or take one away.
func (h *AuthHandler) resolveSessionTenant(ctx context.Context, user *domain.User, requested string) (string, []string, error) {
	tenant, roles, err := h.resolveActingTenant(ctx, user, requested)
	if err != nil {
		return "", nil, err
	}
	if core.MemberOnly(roles) {
		slog.InfoContext(accountContext(ctx, tenant), "session refused: the account holds only the site member role",
			"user_id", user.ID, "tenant", tenant)
		return "", nil, errNotAMember
	}
	return tenant, roles, nil
}

// signInHostTenant returns the tenant a sign-in on the request's host is held
// to, or "" when the host holds it to none. A host mapped to the default tenant
// is the install's shared host, where every tenant's users reach the console,
// so it holds a sign-in to no tenant, as an unmapped host does. The mapping
// still lets anonymous reads there resolve the default tenant.
//
// A mapping names its tenant by the canonical slug, which is how the engine
// names the default tenant everywhere. A spelling the engine never issues is
// not the default tenant, so it stays held, and resolveActingTenant refuses it.
func signInHostTenant(ctx context.Context) string {
	host := core.HostTenantIDFromCtx(ctx)
	if host == core.DefaultTenantSlug {
		return ""
	}
	return host
}

// resolveSignInTenant is resolveSessionTenant for a credential sign-in, which
// acts in the tenant of the host it arrives on when that host names one. A
// mapped domain names its tenant, so the account must be at home there, a
// member there or a super admin, and a requested tenant naming any other is
// refused as a non-member is. A host that names no tenant (the instance's own
// host, one mapped to the default tenant, or one the sole-tenant fallback
// resolved) leaves requested to decide.
//
// Without this, an account of one tenant signing in on another tenant's domain
// would get a session of its home tenant set on that domain.
func (h *AuthHandler) resolveSignInTenant(ctx context.Context, user *domain.User, requested string) (string, []string, error) {
	if host := signInHostTenant(ctx); host != "" {
		if requested != "" && requested != host {
			return "", nil, errNotAMember
		}
		requested = host
	}
	return h.resolveSessionTenant(ctx, user, requested)
}

// holdsStaffMembership reports whether the account holds, in any tenant, a
// membership with a role other than the site member role. No reader is the
// single-tenant install, where nobody holds one.
func holdsStaffMembership(ctx context.Context, members core.MembershipReader, userID uuid.UUID) (bool, error) {
	if members == nil {
		return false, nil
	}
	list, err := members.ListForUser(ctx, userID)
	if err != nil {
		return false, err
	}
	for _, m := range list {
		for _, role := range m.Roles {
			if role != core.RoleSiteMember {
				return true, nil
			}
		}
	}
	return false, nil
}

// hasRole reports whether roles contains name.
func hasRole(roles []string, name string) bool {
	for _, r := range roles {
		if r == name {
			return true
		}
	}
	return false
}

// respondTenantResolution maps a resolveActingTenant failure onto a response.
// A caller who is not a member is told exactly what a wrong password is told.
// A database failure is an outage and says so.
func respondTenantResolution(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errNotAMember) {
		respondErrCode(w, r, http.StatusUnauthorized, i18n.CodeInvalidCredentials, nil)
		return
	}
	respondStoreErrCode(w, r, http.StatusServiceUnavailable, err, i18n.CodeDatabaseError)
}

// Memberships lists every tenant the caller may act in, so a client can offer
// a tenant switcher without guessing. The home tenant is always included, even
// when no membership row names it.
//
// GET /api/admin/auth/memberships
// Auth: any authenticated user. The answer is about the caller alone.
func (h *AuthHandler) Memberships(w http.ResponseWriter, r *http.Request) {
	claims := core.GetClaims(r.Context())
	if claims == nil {
		respondErrCode(w, r, http.StatusUnauthorized, i18n.CodeInvalidCredentials, nil)
		return
	}
	userID, err := uuid.Parse(claims.UserID)
	if err != nil {
		respondErrCode(w, r, http.StatusUnauthorized, i18n.CodeInvalidCredentials, nil)
		return
	}
	user, err := h.users.GetByID(r.Context(), userID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			respondErrCode(w, r, http.StatusUnauthorized, i18n.CodeInvalidCredentials, nil)
			return
		}
		respondStoreErrCode(w, r, http.StatusServiceUnavailable, err, i18n.CodeDatabaseError)
		return
	}

	type entry struct {
		TenantID string   `json:"tenant_id"`
		Roles    []string `json:"roles"`
		Home     bool     `json:"home"`
	}
	out := []entry{{TenantID: user.TenantID, Roles: user.Roles, Home: true}}

	if h.memberships != nil {
		list, err := h.memberships.ListForUser(r.Context(), userID)
		if err != nil {
			respondStoreErrCode(w, r, http.StatusServiceUnavailable, err, i18n.CodeDatabaseError)
			return
		}
		for _, m := range list {
			if m.TenantID == user.TenantID {
				out[0].Roles = core.MembershipRoles(m.Roles, user.Roles)
				continue
			}
			out = append(out, entry{TenantID: m.TenantID, Roles: core.MembershipRoles(m.Roles, user.Roles)})
		}
	}

	respond(w, http.StatusOK, map[string]any{"memberships": out})
}
