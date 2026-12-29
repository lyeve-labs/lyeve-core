package api

import (
	"errors"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// callerConfirmer asks the person at the request's session to prove they are
// its owner. A zero status passes, and any other is the refusal to write.
type callerConfirmer interface {
	confirmCaller(r *http.Request, mfaCode, password string) (int, string)
}

// stepUpAnswer is the confirmation a guarded account change carries. The
// password field of these bodies is the account's new password, so the
// caller's own goes in current_password.
type stepUpAnswer struct {
	MFACode         string `json:"mfa_code"`
	CurrentPassword string `json:"current_password"`
}

// grantsSuperAdmin reports whether roles hold super_admin.
func grantsSuperAdmin(roles []string) bool {
	return slices.Contains(roles, "super_admin")
}

// confirmCaller asks the session's account the step-up the token routes ask,
// which counts against the same lockouts. An API key or an admin token has no
// person at it to ask, so it is refused here as it is on the token routes.
func (h *AuthHandler) confirmCaller(r *http.Request, mfaCode, password string) (int, string) {
	const sessionOnly = "This change is made from a signed-in session."
	if ac := core.GetClaims(r.Context()); ac != nil && (ac.IsAPIKey || ac.AdminTokenID != "") {
		return http.StatusForbidden, sessionOnly
	}
	caller := claimsFromCtx(r)
	if caller == nil {
		return http.StatusForbidden, sessionOnly
	}
	uid, err := uuid.Parse(caller.UserID)
	if err != nil {
		return http.StatusUnauthorized, "session invalidated"
	}
	// A borrowed connection, so the request does not hold one through the
	// password compare that follows.
	u, err := h.users.GetByID(db.WithoutTakingTenantConn(r.Context()), uid)
	if errors.Is(err, domain.ErrNotFound) {
		return http.StatusUnauthorized, "session invalidated"
	}
	if err != nil {
		httpx.LogStoreFailure(r, http.StatusServiceUnavailable, err)
		return http.StatusServiceUnavailable, "account check unavailable"
	}
	return h.stepUp(r, u, mfaCode, password)
}

// confirmCaller asks for the caller's step-up before a change a stolen
// session should not be enough to make: a new super admin, or a password set
// on an account. Each hands whoever holds the session a credential that
// outlives it. It answers false after writing the refusal.
func (h *UsersHandler) confirmCaller(w http.ResponseWriter, r *http.Request, in stepUpAnswer) bool {
	if h.stepUp == nil {
		httpx.ErrorReq(w, r, http.StatusServiceUnavailable, "account check unavailable")
		return false
	}
	if status, msg := h.stepUp.confirmCaller(r, in.MFACode, in.CurrentPassword); status != 0 {
		httpx.ErrorReq(w, r, status, msg)
		return false
	}
	return true
}
