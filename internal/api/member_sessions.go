package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"time"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
	"github.com/lyeve-labs/lyeve-core/pkg/security"
)

// memberAccounts is what the member door needs of the account store beyond
// userStore. *db.UserStore satisfies it.
type memberAccounts interface {
	GetByTenantAddress(ctx context.Context, tenantID, address string) (*domain.User, error)
	SetPassword(ctx context.Context, id uuid.UUID, passwordHash string) (*domain.User, error)
	SetAccountState(ctx context.Context, id uuid.UUID, disabled *bool, expiresAt **time.Time) (*domain.User, error)
}

// memberSessions implements core.MemberSessions over the staff sign-in's own
// handler, so both doors count against the same lockouts, ask for the same
// second factor and keep their refresh tokens in one store.
type memberSessions struct {
	h        *AuthHandler
	accounts memberAccounts
}

var _ core.MemberSessions = (*memberSessions)(nil)

// SignIn implements core.MemberSessions.
func (m *memberSessions) SignIn(ctx context.Context, door core.MemberDoor, address, password string) (session *core.MemberSession, err error) {
	v, err := enterDoor(ctx, door)
	if err != nil {
		return nil, err
	}
	attempt := &signInAttempt{step: "password", email: address}
	defer func() { m.audit(v, attempt, session, err) }()

	user, err := m.find(v, address)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, passwordRefusal(m.h.refuseUnproven(v.ctx, password))
	}
	attempt.account = user.ID
	if err := m.h.provePassword(v.ctx, "member login", user, password, v.fp, v.fp.IP); err != nil {
		return nil, passwordRefusal(err)
	}
	return m.open(v, user)
}

// SignInProven implements core.MemberSessions.
func (m *memberSessions) SignInProven(ctx context.Context, door core.MemberDoor, address string) (session *core.MemberSession, err error) {
	v, err := enterDoor(ctx, door)
	if err != nil {
		return nil, err
	}
	attempt := &signInAttempt{method: "proven_address", step: "address", email: address}
	defer func() { m.audit(v, attempt, session, err) }()

	user, err := m.find(v, address)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, core.ErrMemberRefused
	}
	attempt.account = user.ID
	return m.open(v, user)
}

// VerifyMFA implements core.MemberSessions.
func (m *memberSessions) VerifyMFA(ctx context.Context, door core.MemberDoor, challengeToken, code string) (session *core.MemberSession, err error) {
	v, err := enterDoor(ctx, door)
	if err != nil {
		return nil, err
	}
	attempt := &signInAttempt{step: "second_factor"}
	defer func() { m.audit(v, attempt, session, err) }()

	if m.h.mfaStore == nil {
		return nil, fmt.Errorf("member second factor: no factor store: %w", core.ErrServiceUnavailable)
	}
	claims, err := auth.ParseMemberChallenge([]string{m.h.jwtSecret}, challengeToken)
	if err != nil || claims.TenantID != v.tenant || claims.Site != door.Site || m.h.challengeSpent(v.ctx, claims) {
		return nil, core.ErrMemberRefused
	}
	userID, err := uuid.Parse(claims.UserID)
	if err != nil {
		return nil, core.ErrMemberRefused
	}
	attempt.account = userID
	admitted, err := v.admits(userID)
	if err != nil {
		return nil, err
	}
	if !admitted {
		return nil, core.ErrMemberRefused
	}

	user, refused := m.h.passSecondFactor(v.ctx, userID, claims, challengeToken, code)
	if refused != nil {
		if refused.status >= http.StatusInternalServerError {
			return nil, fmt.Errorf("member second factor: %s: %w", refused.code, core.ErrServiceUnavailable)
		}
		return nil, core.ErrMemberRefused
	}
	// The account may have become staff, or had its sessions ended, since the
	// challenge was issued.
	member, err := m.isMember(v.ctx, user, v.tenant)
	if err != nil {
		return nil, err
	}
	if !member || claims.TokenVersion < user.TokenVersion {
		return nil, core.ErrMemberRefused
	}
	return m.start(v, user)
}

// Refresh implements core.MemberSessions.
func (m *memberSessions) Refresh(ctx context.Context, door core.MemberDoor, refreshToken string) (*core.MemberSession, error) {
	v, err := enterDoor(ctx, door)
	if err != nil {
		return nil, err
	}
	if m.h.refreshTokenStore == nil {
		return nil, fmt.Errorf("member refresh: no refresh token store: %w", core.ErrServiceUnavailable)
	}
	rotated, err := m.h.refreshTokenStore.RotateMember(v.ctx, refreshToken, v.tenant, door.Site, m.h.refreshTokenTTL)
	switch {
	case errors.Is(err, auth.ErrBackendUnavailable):
		return nil, unavailable("member refresh", err)
	case errors.Is(err, auth.ErrTokenRotated):
		return nil, fmt.Errorf("member refresh: %w: %w", err, core.ErrConflict)
	case err != nil:
		return nil, core.ErrMemberRefused
	}

	session, err := m.renew(v, rotated)
	if err != nil && !errors.Is(err, core.ErrMemberRefused) {
		m.h.restoreRefresh(v.ctx, rotated)
	}
	return session, err
}

// renew signs the session of a rotated family for a member the door still
// admits, and ends the family of any other.
func (m *memberSessions) renew(v *visit, rotated *auth.RotateResult) (*core.MemberSession, error) {
	userID, err := uuid.Parse(rotated.UserID)
	if err != nil {
		return nil, unavailable("member refresh: read the account id", err)
	}
	user, err := m.h.refreshedAccount(v.ctx, userID, rotated)
	if errors.Is(err, errSessionEnded) {
		return nil, core.ErrMemberRefused
	}
	if err != nil {
		return nil, unavailable("member refresh: read account", err)
	}
	ok, err := m.mayEnter(v, user)
	if err != nil {
		return nil, err
	}
	if !ok {
		m.h.endFamily(v.ctx, rotated.FamilyID, "of a member the site no longer admits")
		return nil, core.ErrMemberRefused
	}
	session, err := m.sign(v, user, rotated.AuthTime)
	if err != nil {
		return nil, err
	}
	session.RefreshToken = rotated.RefreshToken
	return session, nil
}

// SignOut implements core.MemberSessions. The token version moves first,
// because the family still proves the caller if that write fails and the
// sign-out is tried again. It stays where it is for a family issued under an
// older one: that session ended with a sign-out on another device or a new
// password, and the sessions alive now are not its to end.
func (m *memberSessions) SignOut(ctx context.Context, site, refreshToken string) error {
	tenant := core.TenantIDFromCtx(ctx)
	if tenant == "" {
		return core.ErrTenantRequired
	}
	if m.h.refreshTokenStore == nil {
		return fmt.Errorf("member sign-out: no refresh token store: %w", core.ErrServiceUnavailable)
	}
	familyID, owner, issuedUnder, err := m.h.refreshTokenStore.MemberFamily(ctx, refreshToken, tenant, site)
	if err != nil {
		return unavailable("member sign-out", err)
	}
	if familyID == "" {
		return nil
	}
	userID, err := uuid.Parse(owner)
	if err != nil {
		return unavailable("member sign-out: read the account id", err)
	}
	version, err := m.h.users.GetTokenVersion(ctx, userID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return unavailable("member sign-out: read token version", err)
	}
	if err == nil && issuedUnder >= version {
		if err := m.h.users.BumpTokenVersion(ctx, userID); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return unavailable("member sign-out: bump token version", err)
		}
	}
	if err := m.h.refreshTokenStore.RevokeFamily(ctx, familyID); err != nil {
		return unavailable("member sign-out: revoke refresh token", err)
	}
	return nil
}

// SetPassword implements core.MemberSessions.
func (m *memberSessions) SetPassword(ctx context.Context, userID uuid.UUID, password string) error {
	if err := auth.CheckPassword(m.h.passwordPolicy, password); err != nil {
		return err
	}
	if err := m.requireMember(ctx, userID); err != nil {
		return err
	}
	hash, err := auth.HashPassword(m.h.passwordHashAlgo, password)
	if err != nil {
		return fmt.Errorf("set member password: %w", err)
	}
	if _, err := m.accounts.SetPassword(ctx, userID, hash); err != nil {
		return memberStoreErr("set member password", err)
	}
	m.dropFamilies(ctx, userID)
	return nil
}

// SetState implements core.MemberSessions.
func (m *memberSessions) SetState(ctx context.Context, userID uuid.UUID, disabled bool) error {
	if err := m.requireMember(ctx, userID); err != nil {
		return err
	}
	if _, err := m.accounts.SetAccountState(ctx, userID, &disabled, nil); err != nil {
		return memberStoreErr("set member state", err)
	}
	if disabled {
		m.dropFamilies(ctx, userID)
	}
	return nil
}

// dropFamilies frees the account's refresh families. The write before it
// moved the token version, so they are refused already and a failure here
// leaves no session alive.
func (m *memberSessions) dropFamilies(ctx context.Context, userID uuid.UUID) {
	if m.h.refreshTokenStore == nil {
		return
	}
	if err := m.h.refreshTokenStore.RevokeAllForUser(ctx, userID.String()); err != nil {
		slog.WarnContext(ctx, "member refresh tokens not revoked", "user_id", userID, "err", err)
	}
}

// visit is one call at a member door, checked and ready to use.
type visit struct {
	// ctx borrows a connection for each read, so a request does not hold its
	// own through a password compare.
	ctx    context.Context
	tenant string
	door   core.MemberDoor
	fp     security.DeviceFingerprint
}

func enterDoor(ctx context.Context, door core.MemberDoor) (*visit, error) {
	if door.Site == "" || door.Admit == nil {
		return nil, fmt.Errorf("member door names no site or no grant: %w", core.ErrValidation)
	}
	tenant := core.TenantIDFromCtx(ctx)
	if tenant == "" {
		return nil, core.ErrTenantRequired
	}
	v := &visit{ctx: db.WithoutTakingTenantConn(ctx), tenant: tenant, door: door}
	if ip, err := netip.ParseAddr(door.VisitorAddress); err == nil {
		v.fp.IP = ip.Unmap().WithZone("").String()
	}
	return v, nil
}

func (v *visit) admits(userID uuid.UUID) (bool, error) {
	ok, err := v.door.Admit(v.ctx, userID)
	if err != nil {
		return false, unavailable("read a member's grant", err)
	}
	return ok, nil
}

// find returns the member at address who may enter, and nil for every other
// address: a free one, one held in another tenant, a staff account, a disabled
// one and a member of another site. An address nobody holds goes on as an
// account with an id nobody holds and no role, so it runs the reads a member's
// does and is refused with the rest.
func (m *memberSessions) find(v *visit, address string) (*domain.User, error) {
	// No stored address holds a control character, and Postgres refuses a NUL
	// in a parameter, which would answer as an outage.
	if hasControlChars(address) {
		return nil, nil
	}
	user, err := m.accounts.GetByTenantAddress(v.ctx, v.tenant, address)
	if errors.Is(err, domain.ErrNotFound) {
		user = &domain.User{ID: uuid.New(), TenantID: v.tenant}
	} else if err != nil {
		return nil, unavailable("find member", err)
	}
	ok, err := m.mayEnter(v, user)
	if err != nil {
		return nil, err
	}
	if !ok || !accountActive(user) {
		return nil, nil
	}
	return user, nil
}

// mayEnter reports whether the account is a member the door admits. Both are
// read whatever the first answers, so the reads do not depend on the account.
func (m *memberSessions) mayEnter(v *visit, user *domain.User) (bool, error) {
	member, err := m.isMember(v.ctx, user, v.tenant)
	if err != nil {
		return false, err
	}
	admitted, err := v.admits(user.ID)
	if err != nil {
		return false, err
	}
	return member && admitted, nil
}

// isMember reports whether the account is at home in tenant and holds the site
// member role there and nothing else, in that tenant or any other. A member
// may delete the account, which would end a staff role held elsewhere. A
// trusted issuer's account signs in through its issuer alone, so it is no
// member.
func (m *memberSessions) isMember(ctx context.Context, user *domain.User, tenant string) (bool, error) {
	if user.TenantID != tenant {
		return false, nil
	}
	_, roles, err := m.h.resolveActingTenant(ctx, user, tenant)
	if err != nil {
		return false, unavailable("read a member's roles", err)
	}
	// Read whatever the roles are, so the reads do not depend on the account.
	staff, err := holdsStaffMembership(ctx, m.h.memberships, user.ID)
	if err != nil {
		return false, unavailable("read a member's memberships", err)
	}
	return core.MemberOnly(roles) && !staff && user.PasswordHash != auth.ExternalIssuerMarker, nil
}

// requireMember answers core.ErrNotFound unless userID is a member of the
// context's tenant.
func (m *memberSessions) requireMember(ctx context.Context, userID uuid.UUID) error {
	tenant := core.TenantIDFromCtx(ctx)
	if tenant == "" {
		return core.ErrTenantRequired
	}
	user, err := m.h.users.GetByID(ctx, userID)
	if err != nil {
		return memberStoreErr("read member", err)
	}
	member, err := m.isMember(ctx, user, tenant)
	if err != nil {
		return err
	}
	if !member {
		return fmt.Errorf("read member: %w", core.ErrNotFound)
	}
	return nil
}

// open answers a member who proved who they are: with a session, or with a
// challenge when the account needs a second factor. A passkey is bound to the
// engine's own host, so a member is offered a code alone.
func (m *memberSessions) open(v *visit, user *domain.User) (*core.MemberSession, error) {
	admitted, err := m.h.providerWindowAdmits(v.ctx, user)
	if err != nil {
		return nil, unavailable("read provider window", err)
	}
	if !admitted {
		return nil, core.ErrMemberRefused
	}
	risk, required, err := m.h.secondFactorRequired(v.ctx, user, v.fp, v.tenant)
	if err != nil {
		return nil, unavailable("read a member's second factor", err)
	}
	if required {
		challenge, err := auth.SignMemberChallenge(m.h.jwtSecret, user.ID, v.tenant, v.door.Site, user.TokenVersion)
		if err != nil {
			return nil, fmt.Errorf("sign member challenge: %w", err)
		}
		return &core.MemberSession{ChallengeToken: challenge, MFAMethods: []string{"totp"}}, nil
	}
	session, err := m.start(v, user)
	if err != nil {
		return nil, err
	}
	m.h.recordDeviceLogin(withRisk(v.ctx, risk), user.ID, v.fp, true)
	return session, nil
}

// start signs a new session that begins now, with a refresh family of its own.
func (m *memberSessions) start(v *visit, user *domain.User) (*core.MemberSession, error) {
	now := time.Now()
	session, err := m.sign(v, user, now)
	if err != nil {
		return nil, err
	}
	if m.h.refreshTokenStore != nil {
		rt, err := m.h.refreshTokenStore.IssueForMember(v.ctx, user.ID.String(), v.tenant, v.door.Site, user.TokenVersion, m.h.refreshTokenTTL, now)
		if err != nil {
			slog.ErrorContext(v.ctx, "failed to issue a member's refresh token, continuing without", "user_id", user.ID, "err", err)
		} else {
			session.RefreshToken = rt.RefreshToken
		}
	}
	return session, nil
}

func (m *memberSessions) sign(v *visit, user *domain.User, authTime time.Time) (*core.MemberSession, error) {
	token, err := auth.SignMember(m.h.jwtSecret, m.h.expirySecs, user.ID, v.tenant, v.door.Site, user.TokenVersion, authTime)
	if err != nil {
		return nil, fmt.Errorf("sign member token: %w", err)
	}
	return &core.MemberSession{Token: token, ExpiresIn: m.h.expirySecs}, nil
}

// audit files a member's sign-in under the names a staff one has, with the
// site it was for.
func (m *memberSessions) audit(v *visit, attempt *signInAttempt, session *core.MemberSession, err error) {
	attempt.tenant, attempt.site = v.tenant, v.door.Site
	attempt.status = http.StatusOK
	if err != nil {
		attempt.status = httpx.StoreStatusFor(err)
	}
	attempt.issued = session != nil && session.Token != ""
	m.h.recordSignIn(v.ctx, attempt, v.fp.IP, "")
}

// passwordRefusal is a refusal of the password step as a member's caller sees
// it.
func passwordRefusal(err error) error {
	if errors.Is(err, errComparesBusy) {
		return unavailable("member sign-in", err)
	}
	return core.ErrMemberRefused
}

// memberStoreErr puts an account store's error into the sentinels a plugin
// can test.
func memberStoreErr(op string, err error) error {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return fmt.Errorf("%s: %w", op, core.ErrNotFound)
	case errors.Is(err, domain.ErrConflict):
		return fmt.Errorf("%s: %w: %w", op, err, core.ErrConflict)
	default:
		return unavailable(op, err)
	}
}

func unavailable(op string, err error) error {
	return fmt.Errorf("%s: %w", op, errors.Join(err, core.ErrServiceUnavailable))
}
