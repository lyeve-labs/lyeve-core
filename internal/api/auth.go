package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/reqparse"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
	"github.com/lyeve-labs/lyeve-core/pkg/security/encryption"
)

const csrfCookieName = "__Host-csrf"

// userStore is the subset of db.UserStore methods that AuthHandler uses.
// Satisfied by *db.UserStore (production) and test fakes.
type userStore interface {
	GetByEmail(ctx context.Context, email string) (*domain.User, error)
	GetByTenantProviderEmail(ctx context.Context, tenantID, address string) (*domain.User, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error)
	Count(ctx context.Context) (int64, error)
	Create(ctx context.Context, email, passwordHash string, roles []string, tenantID string) (*domain.User, error)
	CreateFirstAdmin(ctx context.Context, email, passwordHash, tenantID string) (*domain.User, error)
	GetTokenVersion(ctx context.Context, id uuid.UUID) (int, error)
	BumpTokenVersion(ctx context.Context, id uuid.UUID) error
}

// AuthHandler handles login, logout, setup, /me, and token refresh.
type AuthHandler struct {
	users              userStore
	memberships        core.MembershipReader // optional: cross-tenant membership grants
	mfaStore           security.MFAStore
	refreshTokenStore  *auth.RefreshTokenStore     // optional: refresh token rotation
	deviceRiskAssessor security.DeviceRiskAssessor // optional: device fingerprinting
	lockoutChecker     LockoutChecker              // optional: account lockout enforcement
	mfaLockoutChecker  MFALockoutChecker           // always wired. MFA-specific lockout
	pool               db.DB
	jwtSecret          string
	expirySecs         int64
	secureCook         bool                 // true in production (HTTPS)
	passwordHashAlgo   string               // "bcrypt" or "argon2id"
	passwordPolicy     auth.PasswordPolicy  // password complexity rules
	refreshTokenTTL    time.Duration        // TTL for refresh tokens (default 7 days)
	keyStore           *encryption.KeyStore // optional: per-tenant DEK encryption

	// providerWindows answers whether a provider account is inside its
	// tenant's window. Nil applies the default window.
	providerWindows core.ProviderWindowProvider

	// lockoutShared is set when both lockouts live in a backend every replica
	// shares, which changes what a lockout log line can promise an operator.
	lockoutShared bool

	// LockoutConfig controls account lockout behavior.
	MaxFailedAttempts int           // max failed logins before lockout (default 5)
	LockoutWindow     time.Duration // window for counting failures (default 15m)

	// riskBasedMFADisabled, when true, suppresses MFA escalation driven by the
	// device-risk assessor (e.g. "new device" scoring). Set only by in-package
	// tests to isolate risk-driven escalation. Users who have enrolled MFA are
	// STILL challenged. This relaxes risk escalation alone.
	riskBasedMFADisabled bool

	// multiTenant is set when the engine runs MULTI_TENANT=true. First-run
	// setup uses it to provision a default tenant so the bootstrap super_admin
	// has a home instead of being stamped with an empty tenant_id.
	multiTenant bool

	// The tenant roster is supplied by a plugin through core.DefaultTenantFunc
	// and core.TenantValidatorFunc: one registers the implicit default tenant
	// at first-run setup, one tells whether a slug is on the roster. Both are
	// nil when nothing supplies a roster.
	defaultTenant   core.DefaultTenantFunc
	tenantValidator core.TenantValidatorFunc

	// setupToken authorizes first-run setup. Nil refuses every claim.
	setupToken *SetupToken

	// host is the engine host the audit writer stores each sign-in through.
	// Nil records nothing.
	host core.Host

	// compares bounds the password compares in flight, shared by every
	// handler the engine builds.
	compares *compareBound
}

// NewAuthHandler constructs an AuthHandler with the given user store, MFA
// store, DB pool, JWT secret, token expiry, cookie security flag, and optional
// password hash algorithm (default "bcrypt").
func NewAuthHandler(users userStore, mfaStore security.MFAStore, pool db.DB, jwtSecret string, expirySecs int64, secureCook bool, passwordHashAlgo ...string) *AuthHandler {
	algo := "bcrypt"
	if len(passwordHashAlgo) > 0 && passwordHashAlgo[0] != "" {
		algo = passwordHashAlgo[0]
	}
	_ = auth.DecoyHash(algo) // built here, at start, so no sign-in pays for building it
	maxFailedAttempts, lockoutWindow := lockoutPolicy()
	var windows core.ProviderWindowProvider
	if pool != nil {
		windows = config.NewProviderWindows(pool)
	}
	return &AuthHandler{
		providerWindows: windows,
		users:           users, mfaStore: mfaStore, pool: pool,
		jwtSecret: jwtSecret, expirySecs: expirySecs,
		secureCook: secureCook, passwordHashAlgo: algo,
		passwordPolicy:    auth.DefaultPasswordPolicy(),
		refreshTokenTTL:   7 * 24 * time.Hour,
		MaxFailedAttempts: maxFailedAttempts,
		LockoutWindow:     lockoutWindow,
		mfaLockoutChecker: processMFALockout{mem: NewInMemoryMFALockout(0, 0)},
		lockoutChecker:    NewInMemoryLockout(0, 0),
		compares:          passwordCompares,
	}
}

// WithRefreshTokenStore enables refresh token rotation with reuse detection.
func (h *AuthHandler) WithRefreshTokenStore(store *auth.RefreshTokenStore, ttl time.Duration) {
	h.refreshTokenStore = store
	if ttl > 0 {
		h.refreshTokenTTL = ttl
	}
}

// WithDeviceRiskAssessor enables device fingerprinting risk assessment on login.
func (h *AuthHandler) WithDeviceRiskAssessor(ra security.DeviceRiskAssessor) {
	h.deviceRiskAssessor = ra
}

// WithMultiTenant marks the handler as running a multi-tenant deployment. It
// makes first-run setup provision a default tenant, so the bootstrap
// super_admin is stamped with a real tenant_id instead of an empty one.
func (h *AuthHandler) WithMultiTenant(v bool) {
	h.multiTenant = v
}

// WithTenantRegistry hands the handler the two roster operations first-run
// setup and login need. Both come from whichever plugin keeps the tenant
// roster, and both are left nil on an install without one.
func (h *AuthHandler) WithTenantRegistry(ensure core.DefaultTenantFunc, validate core.TenantValidatorFunc) {
	h.defaultTenant = ensure
	h.tenantValidator = validate
}

// WithSetupToken sets the credential POST /api/admin/setup demands. Left
// unset, setup refuses every caller.
func (h *AuthHandler) WithSetupToken(t *SetupToken) {
	h.setupToken = t
}

// LockoutChecker is an optional interface for checking account lockout status.
// A plugin may implement it to track failed logins and enforce a threshold.
type LockoutChecker interface {
	// ReserveAttempt counts one password attempt for the user before the
	// password is checked, in one step with reading the count. It reports
	// false and counts nothing once the window holds limit attempts. A check
	// that read the count and recorded a failure afterwards let every
	// concurrent request that read before the first failure landed through
	// to the password check.
	ReserveAttempt(ctx context.Context, userID uuid.UUID, limit int) (Reservation, bool, error)
	// ReleaseAttempt gives back one reserved attempt whose password was
	// correct. Every other attempt in the window stays counted, wrong ones
	// still in flight included.
	ReleaseAttempt(ctx context.Context, userID uuid.UUID, r Reservation) error
}

// attemptFlights counts an account's password step-ups still in flight. Both
// lockouts the engine ships keep the count, the shared one for every
// replica. A refused step-up reads it to tell a reservation whose check may
// yet give it back from a failure that has settled. A checker without it
// refuses at once.
type attemptFlights interface {
	// AddInFlight moves the key's count by delta, never below zero, and
	// returns the count after the move. A delta of zero reads it.
	AddInFlight(ctx context.Context, key uuid.UUID, delta int) (int, error)
}

// attemptSettleWait bounds how long a refused step-up waits for the checks
// in flight to settle. A waiting step-up stops as soon as nothing is in
// flight, which is one compare after the last check started. The bound ends
// every other wait: on a count that a check left behind without settling,
// as when its replica stopped during the compare, on a count that cannot be
// read, on a correct step-up still queued behind more checks than one bound
// covers, and on refused step-ups whose polls keep each other in flight. A
// compare on a slow host can take over a second, and the bound stays well
// above it.
const attemptSettleWait = 5 * time.Second

// attemptPoll is the first pause before a waiting step-up asks for a
// reservation again. Each pause doubles up to attemptPollMax, so step-ups
// left waiting together ask the backend less and less often.
const (
	attemptPoll    = 10 * time.Millisecond
	attemptPollMax = 50 * time.Millisecond
)

// flightSettleTimeout bounds the write that takes a check out of flight. It
// runs apart from the request, so a client that leaves during the compare
// still settles its check.
const flightSettleTimeout = 2 * time.Second

// flightLogEvery is the least time between two warnings that the count of
// checks in flight could not be read or written, so an outage of the shared
// backend logs one line per interval rather than several per request.
const flightLogEvery = 10 * time.Second

var (
	flightFailuresSinceLog atomic.Int64
	flightFailureLoggedAt  atomic.Int64 // unix nanoseconds of the last warning
)

// WithLockoutChecker wires an optional lockout checker. When set, the Login
// handler reserves an attempt before password verification and refuses once
// the threshold is reached.
func (h *AuthHandler) WithLockoutChecker(lc LockoutChecker) {
	h.lockoutChecker = lc
}

// WithSharedLockoutBackend moves the password and MFA lockouts into backend,
// which every replica of the deployment shares. The attempt limits then hold
// across replicas and survive a restart, and a used MFA challenge is refused
// on every replica. A nil backend keeps the in-process lockouts.
func (h *AuthHandler) WithSharedLockoutBackend(backend core.CacheBackend) {
	if backend == nil {
		return
	}
	h.lockoutChecker = NewSharedLockout(backend, h.LockoutWindow)
	h.mfaLockoutChecker = NewSharedMFALockout(backend, 0, 0)
	h.lockoutShared = true
}

// passwordAttempt is what one password check reserved: an attempt against
// a narrow counter of the account, the requester's network for a sign-in or
// the step-up counter for a step-up, and one against the account from every
// network.
type passwordAttempt struct {
	narrowKey  uuid.UUID
	narrow     Reservation
	accountKey uuid.UUID
	account    Reservation
	// flights counts the check in flight under accountKey until it settles,
	// or is nil when nothing counts it.
	flights attemptFlights
	// failures and limit are the count and the limit that refused the
	// attempt, for the line that reports a lockout.
	failures, limit int
}

// reservePasswordAttempt counts one password sign-in before the password is
// checked, against the account from the requester's network and against the
// account from every network. Counting per account alone let anyone who knew
// an address keep its owner out: five wrong passwords from anywhere refused
// the correct one from everywhere. Wrong passwords now lock out only the
// network that sent them, at MaxFailedAttempts, and accountAttemptCeiling
// bounds a guesser who spreads attempts over many networks.
//
// It reports false when either count is at its limit. An attempt the
// ceiling refuses gives back its network attempt, which was never checked.
//
// Both counts belong to the account's current password (see
// credentialAttemptKey), so a reset lifts them.
func (h *AuthHandler) reservePasswordAttempt(r *http.Request, u *domain.User) (passwordAttempt, bool, error) {
	account := credentialAttemptKey(u)
	return h.reserveAttempt(r.Context(), u.ID, account, networkAttemptKey(account, requesterNet(reqparse.RemoteIP(r))))
}

// reserveStepUpAttempt counts one password step-up before the password is
// checked, against the account's step-up counter at MaxFailedAttempts and
// against accountAttemptCeiling. Only a caller holding the account's session
// reaches a step-up, so an outsider cannot spend its count, and counting it
// per network would let a stolen session guess five times from every network
// it switched to.
//
// A reservation is held until its check settles: a correct password gives it
// back, a wrong one keeps it. Correct step-ups checked at once can therefore
// fill the count, so a refused step-up waits while the account has step-ups
// in flight on any replica, asking again as they settle, and is refused once
// none is left. It is still counted only below the limit, so the bound on
// wrong passwords checked holds. Sign-in never waits: only an account that
// exists has checks in flight, so a wait there would time an existing account
// apart from an unknown one. A step-up runs behind the account's own session
// and tells an outsider nothing.
func (h *AuthHandler) reserveStepUpAttempt(ctx context.Context, u *domain.User) (passwordAttempt, bool, error) {
	account := credentialAttemptKey(u)
	narrow := stepUpAttemptKey(account)
	flights, _ := h.lockoutChecker.(attemptFlights)
	if flights == nil {
		return h.reserveAttempt(ctx, u.ID, account, narrow)
	}
	deadline := time.Now().Add(attemptSettleWait)
	pause := attemptPoll
	for settled := false; ; {
		// The step-up is in flight before it reserves, so no attempt reads
		// a count full of reservations with nothing in flight behind them.
		h.moveInFlight(ctx, flights, u.ID, account, 1)
		a, ok, err := h.reserveAttempt(ctx, u.ID, account, narrow)
		if ok {
			a.flights = flights
			return a, true, nil
		}
		others, read := h.moveInFlight(ctx, flights, u.ID, account, -1)
		if err != nil || settled || ctx.Err() != nil || !time.Now().Before(deadline) {
			return a, false, err
		}
		// Once nothing is in flight, ask once more: the check that settled
		// last may have given its reservation back after this ask. A count
		// that could not be read is not settled, so the step-up keeps
		// waiting until the bound.
		if settled = read && others == 0; !settled {
			time.Sleep(pause)
			pause = min(2*pause, attemptPollMax)
		}
	}
}

func (h *AuthHandler) reserveAttempt(ctx context.Context, userID, accountKey, narrowKey uuid.UUID) (passwordAttempt, bool, error) {
	a := passwordAttempt{narrowKey: narrowKey, accountKey: accountKey}
	if h.lockoutChecker == nil {
		return a, true, nil
	}
	var ok bool
	var err error
	a.narrow, ok, err = h.lockoutChecker.ReserveAttempt(ctx, a.narrowKey, h.MaxFailedAttempts)
	if err != nil || !ok {
		a.failures, a.limit = a.narrow.Count, h.MaxFailedAttempts
		return a, false, err
	}
	a.account, ok, err = h.lockoutChecker.ReserveAttempt(ctx, a.accountKey, accountAttemptCeiling)
	if err != nil || !ok {
		h.releaseReservation(ctx, userID, a.narrowKey, a.narrow)
		a.failures, a.limit = a.account.Count, accountAttemptCeiling
		return a, false, err
	}
	return a, true, nil
}

// releasePasswordAttempt gives back the attempts a correct password
// reserved, and only those, so the wrong passwords in the window stay
// counted. A release that fails is logged and changes no answer.
func (h *AuthHandler) releasePasswordAttempt(ctx context.Context, userID uuid.UUID, a passwordAttempt) {
	if h.lockoutChecker == nil {
		return
	}
	h.releaseReservation(ctx, userID, a.narrowKey, a.narrow)
	h.releaseReservation(ctx, userID, a.accountKey, a.account)
	h.settlePasswordAttempt(ctx, userID, a)
}

// settlePasswordAttempt ends the attempt's check in flight. A wrong password
// settles and keeps its reservation. A released attempt settles after its
// reservation is given back, so an attempt that sees nothing in flight finds
// every reservation it may take.
func (h *AuthHandler) settlePasswordAttempt(ctx context.Context, userID uuid.UUID, a passwordAttempt) {
	if a.flights != nil {
		h.moveInFlight(ctx, a.flights, userID, a.accountKey, -1)
	}
}

// moveInFlight moves the account's count of checks in flight and returns
// the count after the move, and whether the move succeeded. A move out of
// flight runs apart from the request, so a client that leaves cannot drop
// it. A failure is logged at most once per flightLogEvery.
func (h *AuthHandler) moveInFlight(ctx context.Context, flights attemptFlights, userID, key uuid.UUID, delta int) (int, bool) {
	if delta < 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), flightSettleTimeout)
		defer cancel()
	}
	n, err := flights.AddInFlight(ctx, key, delta)
	if err != nil {
		flightFailuresSinceLog.Add(1)
		now := time.Now().UnixNano()
		last := flightFailureLoggedAt.Load()
		if now-last >= int64(flightLogEvery) && flightFailureLoggedAt.CompareAndSwap(last, now) {
			slog.WarnContext(ctx, "failed to count lockout attempts in flight",
				"err", err, "user_id", userID, "failures", flightFailuresSinceLog.Swap(0))
		}
		return 0, false
	}
	return n, true
}

func (h *AuthHandler) releaseReservation(ctx context.Context, userID, key uuid.UUID, r Reservation) {
	if err := h.lockoutChecker.ReleaseAttempt(ctx, key, r); err != nil {
		slog.WarnContext(ctx, "failed to release lockout attempt", "err", err, "user_id", userID)
	}
}

// releaseMFAAttempt gives back the code attempt a request reserved, when the
// code verified or the store failed before it could be judged, so neither a
// correct code nor an outage counts against the owner. Only that attempt is
// given back. A release that fails is logged.
func (h *AuthHandler) releaseMFAAttempt(ctx context.Context, userID uuid.UUID, r Reservation) {
	if err := h.mfaLockoutChecker.ReleaseMFAAttempt(ctx, userID, r); err != nil {
		slog.WarnContext(ctx, "failed to release mfa attempt", "err", err, "user_id", userID)
	}
}

// lockoutScopeNote says where a lockout lives, for the lines that report one.
func (h *AuthHandler) lockoutScopeNote() string {
	if h.lockoutShared {
		return "the response is identical to a wrong password by design; the lock is in the shared cache backend and holds on every replica"
	}
	return "the response is identical to a wrong password by design; the lock is in-process and clears on restart"
}

// WithKeyStore wires the per-tenant DEK encryption KeyStore.
// When set, MFAVerify decrypts TOTP secrets using core/encryption.DecryptValue
// with a per-tenant DEK instead of the deprecated auth.DecryptSecret.
func (h *AuthHandler) WithKeyStore(ks *encryption.KeyStore) {
	h.keyStore = ks
}

// WithPasswordPolicy overrides the default password policy.
func (h *AuthHandler) WithPasswordPolicy(p auth.PasswordPolicy) {
	h.passwordPolicy = p
}

// collectFingerprint extracts the device fingerprint signals from an HTTP request.
// Callers should run this AFTER proxy IP resolution (middleware.ClientAddress).
func collectFingerprint(r *http.Request) security.DeviceFingerprint {
	ip := reqparse.ClientIP(r)
	// Build a stable header hash from fingerprint-relevant headers.
	var headerParts []string
	for _, k := range []string{"Accept", "Accept-Language", "Accept-Encoding"} {
		if v := r.Header.Get(k); v != "" {
			headerParts = append(headerParts, k+"="+v)
		}
	}
	for _, k := range []string{"Sec-CH-UA", "Sec-CH-UA-Platform", "Sec-CH-UA-Mobile"} {
		if v := r.Header.Get(k); v != "" {
			headerParts = append(headerParts, k+"="+v)
		}
	}
	headerHash := ""
	if len(headerParts) > 0 {
		h := sha256.Sum256([]byte(strings.Join(headerParts, "|")))
		headerHash = hex.EncodeToString(h[:])
	}

	return security.DeviceFingerprint{
		UserAgent:      r.UserAgent(),
		IP:             ip,
		TLSFingerprint: r.Header.Get("X-TLS-Fingerprint"),
		HeaderHash:     headerHash,
	}
}

// SetupStatus reports whether initial setup has been completed.
