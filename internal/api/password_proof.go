package api

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
)

// errPasswordRefused is the one answer of provePassword for a wrong password,
// a locked account and a lockout that cannot be read.
var errPasswordRefused = errors.New("password refused")

// provePassword is the password step every sign-in shares: the lockout, the
// compare and the record of a failure. It answers nil for the account's
// password, errPasswordRefused, or errComparesBusy when no compare ran. door
// opens each log line, and ip is the address whose network the attempt counts
// against.
//
// A refusal by the lockout has to look exactly like a wrong password, or the
// lockout becomes the enumeration oracle the sign-in is built to avoid. Only
// an account that exists can be locked, so a status, a code or a fast answer
// of its own would each confirm the address. The decoy compare closes the
// timing half: without it a locked account answers in under two milliseconds
// against roughly fifty for every other refusal.
//
// The attempt is counted before the password is checked, in the same step
// that reads the count, so concurrent wrong passwords cannot all read a count
// under the limit and all be checked. A correct password gives back its own
// attempt.
func (h *AuthHandler) provePassword(ctx context.Context, door string, user *domain.User, password string, fp security.DeviceFingerprint, ip string) error {
	lock, reserved, err := h.reservePasswordAttempt(ctx, user, ip)
	if err != nil {
		slog.WarnContext(failedAttemptContext(ctx, user), door+": lockout check failed, failing closed", "err", err, "user_id", user.ID)
		return h.refuseUnproven(ctx, password)
	}
	if !reserved {
		// A locked account is invisible to the caller. It must not be
		// invisible to the operator as well: the lock lives in memory or a
		// cache backend, nothing in the database reflects it, and the only
		// outward sign is a 401 that reads as a bad credential.
		slog.WarnContext(failedAttemptContext(ctx, user), door+" refused: account is locked out",
			"user_id", user.ID,
			"failures", lock.failures,
			"max_attempts", lock.limit,
			"window", h.LockoutWindow,
			"note", h.lockoutScopeNote())
		return h.refuseUnproven(ctx, password)
	}

	if err := h.checkPassword(ctx, user.PasswordHash, password); err != nil {
		if errors.Is(err, errComparesBusy) {
			// The password was not checked, so the attempt does not count.
			h.releasePasswordAttempt(ctx, user.ID, lock)
			return err
		}
		// A failed password check has to reach the operator. Five of them in
		// the window lock their network out of the account, and the refusal
		// after that is indistinguishable from this one, so without this line
		// a lockout investigation could see neither what locked the account
		// nor what spent its attempts.
		//
		// Info, not Warn: a mistyped password is ordinary traffic and a WARN
		// per typo buries the lines that matter. No email and no credential,
		// only the id the lockout counts against, whether a credential arrived
		// at all (an empty one means a truncated or malformed body rather than
		// a wrong password) and whether the stored hash was present.
		slog.InfoContext(failedAttemptContext(ctx, user), door+" failed: password did not verify",
			"user_id", user.ID,
			"credential_supplied", password != "",
			"hash_present", user.PasswordHash != "",
			"algo", h.passwordHashAlgo)
		h.recordDeviceLogin(deviceHistoryContext(ctx, user.TenantID), user.ID, fp, false)
		return errPasswordRefused
	}
	h.releasePasswordAttempt(ctx, user.ID, lock)
	return nil
}

// refuseUnproven refuses a password with nothing to check it against, at the
// cost of a wrong one. It takes the same bound as a real compare, so a
// refusal for capacity says nothing about the account either.
func (h *AuthHandler) refuseUnproven(ctx context.Context, password string) error {
	if errors.Is(h.checkPassword(ctx, auth.DecoyHash(h.passwordHashAlgo), password), errComparesBusy) {
		return errComparesBusy
	}
	return errPasswordRefused
}

// recordDeviceLogin hands a sign-in's outcome to the risk assessor when one is
// wired. A record that fails is logged and changes no answer.
func (h *AuthHandler) recordDeviceLogin(ctx context.Context, userID uuid.UUID, fp security.DeviceFingerprint, success bool) {
	if h.deviceRiskAssessor == nil {
		return
	}
	if err := h.deviceRiskAssessor.RecordLogin(ctx, userID, fp, success); err != nil {
		slog.WarnContext(ctx, "failed to record login attempt", "err", err)
	}
}
