package httpx

import (
	"errors"
	"net/http"
	"strings"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// ConfirmStepUp asks the person at the session to prove they own it before a
// change a stolen session should not be enough to make, such as one that
// leaves behind a credential the session's end does not revoke. The check is
// the one the engine asks before it issues an admin token, it counts against
// the same lockouts, and each refusal is worded as the token routes word it.
// The plugin that owns host needs CapStepUp.
//
// An account with an authenticator app confirms with a current code and
// nothing else, so a password alone never stands in for its second factor.
// One whose only second factor is a passkey is refused for the same reason.
// The probe sends no answer, which the engine refuses before it counts
// anything. A request with no person at it, an API key or an admin token, has
// no factor to give and is refused.
//
// It answers false after writing the refusal.
func ConfirmStepUp(w http.ResponseWriter, r *http.Request, host core.Host, mfaCode, password string) bool {
	checker, ok := host.(core.StepUpChecker)
	if !ok {
		Error(w, http.StatusServiceUnavailable, "account check unavailable")
		return false
	}
	factor, answer := core.StepUpCode, strings.TrimSpace(mfaCode)
	switch err := checker.CheckStepUp(r, core.StepUpCode, ""); {
	case errors.Is(err, core.ErrStepUpRequired):
		if answer == "" {
			Error(w, http.StatusForbidden, "mfa_code is required: this account has MFA enrolled.")
			return false
		}
	case errors.Is(err, core.ErrStepUpPasskeyOnly):
		Error(w, http.StatusForbidden, "This account's only second factor is a passkey, which cannot confirm this change.")
		return false
	case errors.Is(err, core.ErrStepUpUnavailable):
		factor, answer = core.StepUpPassword, password
	default:
		Error(w, http.StatusServiceUnavailable, "account check unavailable")
		return false
	}
	err := checker.CheckStepUp(r, factor, answer)
	switch {
	case err == nil:
		return true
	case errors.Is(err, core.ErrStepUpRequired):
		Error(w, http.StatusForbidden, "password is required to confirm this change.")
	case errors.Is(err, core.ErrStepUpReplayed):
		Error(w, http.StatusForbidden, "This MFA code was already used. Wait for the next one.")
	case errors.Is(err, core.ErrStepUpRefused) && factor == core.StepUpCode:
		Error(w, http.StatusForbidden, "The MFA code is not valid.")
	case errors.Is(err, core.ErrStepUpRefused):
		Error(w, http.StatusForbidden, "The password is not valid.")
	case errors.Is(err, core.ErrStepUpLocked) && factor == core.StepUpCode:
		Error(w, http.StatusTooManyRequests, "Too many MFA attempts. Try again later.")
	case errors.Is(err, core.ErrStepUpLocked):
		Error(w, http.StatusTooManyRequests, "Too many failed password attempts. Try again later.")
	case errors.Is(err, core.ErrStepUpUnavailable):
		Error(w, http.StatusForbidden, "This change needs a signed-in session whose account has a password or an authenticator app.")
	default:
		Error(w, http.StatusServiceUnavailable, "account check unavailable")
	}
	return false
}
