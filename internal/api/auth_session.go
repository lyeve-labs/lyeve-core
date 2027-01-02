package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/i18n"
	"github.com/lyeve-labs/lyeve-core/internal/jsonpool"
	apimw "github.com/lyeve-labs/lyeve-core/internal/middleware"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
	"github.com/lyeve-labs/lyeve-core/pkg/reqparse"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
)

// Logout clears the session cookie and revokes the refresh token family.
// POST /api/admin/auth/logout
// Body: {"refresh_token": "..."} (optional, names the family to revoke)
//
// A revocation the store could not write answers 503 after the cookies are
// cleared: the tokens still work, and the client has to know to retry.
func (h *AuthHandler) Logout(w http.ResponseWriter, r *http.Request) {
	// The refresh_token body names the session to end.
	var body struct {
		RefreshToken string `json:"refresh_token"`
	}
	_ = jsonpool.DecodeJSON(r.Body, &body) // the body is optional

	var revokeErr error
	// Only the caller's own token revokes its family: the store checks the
	// token's hash and the family's owner, so naming a family is not enough.
	if claims := claimsFromCtx(r); body.RefreshToken != "" && h.refreshTokenStore != nil && claims != nil {
		if err := h.refreshTokenStore.RevokeOwnFamily(r.Context(), body.RefreshToken, claims.UserID); err != nil {
			revokeErr = fmt.Errorf("revoke refresh token family on logout: %w", err)
		}
	}

	http.SetCookie(w, &http.Cookie{
		Name:     security.SessionCookieNameFor(h.secureCook),
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   h.secureCook,
		SameSite: http.SameSiteStrictMode,
	})
	h.clearCSRFCookie(w)

	// Bump token_version to invalidate all outstanding access tokens.
	if claims := claimsFromCtx(r); claims != nil {
		if uid, err := uuid.Parse(claims.UserID); err == nil {
			if err := h.users.BumpTokenVersion(r.Context(), uid); err != nil {
				revokeErr = errors.Join(revokeErr, fmt.Errorf("bump token version on logout: %w", err))
			}
		}
	}

	if revokeErr != nil {
		httpx.StoreError(w, r, revokeErr, "The session could not be ended. Try again.")
		return
	}
	respond(w, http.StatusOK, map[string]string{"message": "logged out"})
}

// Me returns the currently authenticated user.
// GET /api/admin/auth/me
func (h *AuthHandler) Me(w http.ResponseWriter, r *http.Request) {
	claims := claimsFromCtx(r)
	if claims == nil {
		respondErrCode(w, r, http.StatusUnauthorized, i18n.CodeUnauthorized, nil)
		return
	}
	respond(w, http.StatusOK, map[string]any{
		"id":    claims.UserID,
		"email": claims.Email,
		"roles": claims.Roles,
		// The tenant this request acts in, as resolved from the token, a
		// super admin's X-Tenant-ID or the address. It can differ from the
		// account's own, and no client can work it out alone.
		"tenant_id": core.TenantIDFromCtx(r.Context()),
	})
}

// Token issues a Bearer token for external API clients.
// POST /api/v1/auth/token
// Body: {"email": "...", "password": "..."}
// Auth: public (rate-limited).
func (h *AuthHandler) Token(w http.ResponseWriter, r *http.Request) {
	attempt := watchSignIn(w, "password")
	w = attempt
	defer h.auditSignIn(r, attempt)
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		// Tenant names which of the caller's tenants this token acts in.
		// Empty means their home tenant.
		Tenant string `json:"tenant"`
	}
	if err := jsonpool.DecodeJSON(r.Body, &body); err != nil {
		respondErrCode(w, r, http.StatusBadRequest, i18n.CodeInvalidBody, nil)
		return
	}
	attempt.email = body.Email

	if body.Email == "" || body.Password == "" {
		respondErrCode(w, r, http.StatusUnauthorized, i18n.CodeInvalidCredentials, nil)
		return
	}

	// Same reasoning as Login: a control character rules the address out before
	// the database sees it, and answering 503 there would turn malformed input into
	// a reported outage.
	if hasControlChars(body.Email) {
		respondPasswordRefusal(w, r, h.refuseUnproven(r.Context(), body.Password))
		return
	}

	user, err := h.passwordAccount(r.Context(), body.Email, body.Tenant)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			// Enumeration prevention: unknown email -> decoy compare.
			respondPasswordRefusal(w, r, h.refuseUnproven(r.Context(), body.Password))
			return
		}
		respondStoreErrCode(w, r, http.StatusServiceUnavailable, err, i18n.CodeDatabaseError)
		return
	}
	attempt.account, attempt.tenant = user.ID, user.TenantID

	// The public rate limiter bounds throughput, not attempts, so the count
	// provePassword keeps is what limits guessing on this endpoint.
	fp := collectFingerprint(r)
	if err := h.provePassword(r.Context(), "token login", user, body.Password, fp, reqparse.RemoteIP(r)); err != nil {
		respondPasswordRefusal(w, r, err)
		return
	}

	if !h.respondIfPasswordSignInRefused(w, r, user) {
		return
	}

	actingTenant, actingRoles, err := h.resolveSignInTenant(r.Context(), user, body.Tenant)
	if err != nil {
		respondTenantResolution(w, r, err)
		return
	}
	attempt.tenant = actingTenant

	// A password alone never becomes a session for an account that holds a
	// second factor. The caller gets the same challenge the console's sign-in
	// answers, and completes it at the mfa-verify route.
	if _, answered := h.respondIfSecondFactorRequired(w, r, user, fp, actingRoles, actingTenant); answered {
		return
	}

	token, err := auth.Sign(h.jwtSecret, h.expirySecs, user.ID, user.SignInEmail(), actingRoles, actingTenant, user.TokenVersion, time.Now())
	if err != nil {
		respondErrCode(w, r, http.StatusInternalServerError, i18n.CodeTokenSignFailed, nil)
		return
	}

	attempt.issued, attempt.tenant = true, actingTenant
	respond(w, http.StatusOK, map[string]any{
		"token":      token,
		"expires_in": h.expirySecs,
	})
}

func (h *AuthHandler) setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     security.SessionCookieNameFor(h.secureCook),
		Value:    token,
		Path:     "/",
		MaxAge:   int(h.expirySecs),
		HttpOnly: true,
		Secure:   h.secureCook,
		SameSite: http.SameSiteStrictMode,
	})
}

// generateCSRFToken creates a cryptographically random 32-byte CSRF token.
// Uses crypto/rand and base64url encoding (43 chars, no padding).
func generateCSRFToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// setCSRFCookie sets the __Host-csrf cookie for the double-submit cookie pattern.
// The cookie is NOT HttpOnly so JavaScript can read it and send it as X-CSRF-Token.
// Uses __Host- prefix which requires Secure, Path=/, and no Domain (browser-enforced).
func (h *AuthHandler) setCSRFCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     apimw.CSRFCookieNameFor(h.secureCook),
		Value:    token,
		Path:     "/",
		MaxAge:   int(h.expirySecs),
		HttpOnly: false,
		Secure:   h.secureCook,
		SameSite: http.SameSiteStrictMode,
	})
}

// clearCSRFCookie removes the CSRF cookie (used on logout).
func (h *AuthHandler) clearCSRFCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     apimw.CSRFCookieNameFor(h.secureCook),
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: false,
		Secure:   h.secureCook,
		SameSite: http.SameSiteStrictMode,
	})
}

// Refresh exchanges a refresh token for a new access token + refresh token pair.
// POST /api/admin/auth/refresh
// Body: {"refresh_token": "..."}
// Auth: public (rate-limited).
func (h *AuthHandler) Refresh(w http.ResponseWriter, r *http.Request) {
	if h.refreshTokenStore == nil {
		respondErrCode(w, r, http.StatusNotImplemented, i18n.CodeRefreshNotEnabled, nil)
		return
	}

	var body struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := jsonpool.DecodeJSON(r.Body, &body); err != nil || body.RefreshToken == "" {
		respondErrCode(w, r, http.StatusBadRequest, i18n.CodeInvalidBody, nil)
		return
	}

	rotated, err := h.refreshTokenStore.Rotate(r.Context(), body.RefreshToken, h.refreshTokenTTL)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrBackendUnavailable):
			// Nothing is known about the token, so 401 would be a lie that
			// costs the caller its session. 503 asks it to come back.
			respondStoreErrCode(w, r, http.StatusServiceUnavailable, err, i18n.CodeSessionStoreUnavailable)
		case errors.Is(err, auth.ErrTokenRotated):
			// Another request traded this token a moment ago. The client
			// carries on with the successor, so the session stays.
			respondErrCode(w, r, http.StatusConflict, i18n.CodeTokenRotated, nil)
		case errors.Is(err, auth.ErrTokenReuse):
			respondErrCode(w, r, http.StatusUnauthorized, i18n.CodeTokenReuse, nil)
		case errors.Is(err, auth.ErrFamilyRevoked):
			respondErrCode(w, r, http.StatusUnauthorized, i18n.CodeSessionRevoked, nil)
		case errors.Is(err, auth.ErrTokenExpired):
			respondErrCode(w, r, http.StatusUnauthorized, i18n.CodeTokenExpired, nil)
		default:
			respondErrCode(w, r, http.StatusUnauthorized, i18n.CodeUnauthorized, nil)
		}
		return
	}

	restore := func() { h.restoreRefresh(r.Context(), rotated) }

	// A sign-in on a tenant's mapped domain acts in that tenant, so a family of
	// any other tenant presented there comes from an earlier login that signed
	// the account's home tenant on the domain. It ends here rather than renew
	// that session's cookie on a host it does not belong to.
	if host := signInHostTenant(r.Context()); host != "" && rotated.TenantID != host {
		h.endFamily(r.Context(), rotated.FamilyID, "presented on another tenant's domain")
		respondErrCode(w, r, http.StatusUnauthorized, i18n.CodeUnauthorized, nil)
		return
	}

	// Load user data for the new access token claims.
	userID, err := uuid.Parse(rotated.UserID)
	if err != nil {
		restore()
		respondErrCode(w, r, http.StatusInternalServerError, i18n.CodeInternalError, nil)
		return
	}

	user, err := h.refreshedAccount(r.Context(), userID, rotated)
	if errors.Is(err, errSessionEnded) {
		// Generic, so the answer does not say whether the account exists.
		respondErrCode(w, r, http.StatusUnauthorized, i18n.CodeUnauthorized, nil)
		return
	}
	if err != nil {
		restore()
		respondStoreErrCode(w, r, http.StatusServiceUnavailable, err, i18n.CodeDatabaseError)
		return
	}

	// Acting tenant
	// The family record remembers which tenant the session was acting in.
	// Signing user.TenantID here instead would move anyone who had switched
	// tenants back to their home one at the first refresh, with the home roles
	// attached: a privilege change nobody asked for, on a timer.
	//
	// Re-resolving rather than replaying the stored value re-checks the
	// membership, so revoking someone's access to a tenant ends their session
	// there at the next refresh instead of at token expiry.
	actingTenant, actingRoles, err := h.resolveSessionTenant(r.Context(), user, rotated.TenantID)
	if err != nil {
		if !errors.Is(err, errNotAMember) {
			restore()
		}
		respondTenantResolution(w, r, err)
		return
	}

	accessToken, err := auth.Sign(h.jwtSecret, h.expirySecs, user.ID, user.SignInEmail(), actingRoles, actingTenant, user.TokenVersion, rotated.AuthTime)
	if err != nil {
		restore()
		respondErrCode(w, r, http.StatusInternalServerError, i18n.CodeTokenSignFailed, nil)
		return
	}

	csrfToken, err := generateCSRFToken()
	if err != nil {
		restore()
		respondErrCode(w, r, http.StatusInternalServerError, i18n.CodeInternalError, nil)
		return
	}

	h.setSessionCookie(w, accessToken)
	h.setCSRFCookie(w, csrfToken)
	respond(w, http.StatusOK, map[string]any{
		"token":         accessToken,
		"refresh_token": rotated.RefreshToken,
		"csrf_token":    csrfToken,
		"expires_in":    h.expirySecs,
	})
}

// restoreRefresh takes back a rotation whose answer never left. The new
// refresh token leaves only in that answer. A failure on the way there answers
// 5xx, and the client keeps the token it sent, so that token becomes current
// again and its retry is not read as replay. A refusal leaves the rotation in
// place: the session it refused stays ended.
func (h *AuthHandler) restoreRefresh(ctx context.Context, rotated *auth.RotateResult) {
	if err := h.refreshTokenStore.Unrotate(engine.Detach(ctx), rotated, h.refreshTokenTTL); err != nil {
		slog.WarnContext(ctx, "restore refresh token after a failed refresh", "err", err)
	}
}

// endFamily revokes a family whose session is over. The refusal that follows
// stands without it, so a failure is logged.
func (h *AuthHandler) endFamily(ctx context.Context, familyID, why string) {
	if err := h.refreshTokenStore.RevokeFamily(ctx, familyID); err != nil {
		slog.WarnContext(ctx, "revoke refresh family "+why, "err", err)
	}
}

// errSessionEnded reports that a refresh family's account may hold no session
// any more.
var errSessionEnded = errors.New("the session has ended")

// refreshedAccount reads the live account a rotated family belongs to. It
// answers errSessionEnded for an account that is gone, disabled or expired,
// and for a family issued before the account's token_version moved (logout on
// any device, a disable, a password set). Signing with the live version would
// otherwise hand that family a session the bump was meant to end, and logout
// revokes only the family it is shown. Any other error is a store that could
// not answer.
func (h *AuthHandler) refreshedAccount(ctx context.Context, userID uuid.UUID, rotated *auth.RotateResult) (*domain.User, error) {
	user, err := h.users.GetByID(ctx, userID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, errSessionEnded
	}
	if err != nil {
		return nil, err
	}
	if !accountActive(user) {
		return nil, errSessionEnded
	}
	if rotated.TokenVersion < user.TokenVersion {
		h.endFamily(ctx, rotated.FamilyID, "issued under an older token version")
		return nil, errSessionEnded
	}
	return user, nil
}

// accountActive reports whether the account is neither disabled nor past its
// expiry.
func accountActive(u *domain.User) bool {
	return !u.Disabled && (u.ExpiresAt == nil || !time.Now().After(*u.ExpiresAt))
}

// safeUser strips password_hash from the response.
//
// A tenant-local account answers with the address its provider asserted as
// its email, so a console keeps one shape for every account, and tenant_local
// marks it: the account belongs to its tenant alone and its stored email is a
// key.
func safeUser(u *domain.User) map[string]any {
	out := map[string]any{
		"id":           u.ID.String(),
		"email":        u.SignInEmail(),
		"tenant_local": core.IsTenantLocalEmail(u.ID, u.Email),
		"roles":        u.Roles,
		"tenant_id":    u.TenantID,
		"disabled":     u.Disabled,
		"created_at":   u.CreatedAt,
	}
	if u.ExpiresAt != nil {
		out["expires_at"] = u.ExpiresAt
	}
	return out
}
