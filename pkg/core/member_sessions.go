package core

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// MemberSessions signs people in to one built site, and keeps, renews and
// ends their sessions. The engine keeps the password check, the lockout, the
// second factor and the refresh tokens, so a plugin that serves a site's
// member routes holds none of them.
//
// The tenant is the one in the context, and a call without one answers
// ErrTenantRequired. A member is an account of that tenant which holds
// RoleSiteMember and no other role, there or in any other tenant. Every other
// account, a super admin's included, is answered as an address nobody holds.
//
// ErrMemberRefused is the one refusal of every call that yields a session. A
// wrong password, a locked account, a wrong code, a spent challenge and a
// session that has ended all answer it, so a caller cannot tell them apart.
// An error that wraps ErrServiceUnavailable is state the engine could not read
// or a password it had no capacity to check, and the person may try again.
type MemberSessions interface {
	// SignIn checks the password of the member at address.
	SignIn(ctx context.Context, door MemberDoor, address, password string) (*MemberSession, error)
	// SignInProven signs in the member at address without a password. The
	// caller has proved that the person reads the address, as a mailed link
	// does. The second factor is still asked for.
	SignInProven(ctx context.Context, door MemberDoor, address string) (*MemberSession, error)
	// VerifyMFA completes the challenge a sign-in at the same site answered,
	// with a code from the member's authenticator app.
	VerifyMFA(ctx context.Context, door MemberDoor, challengeToken, code string) (*MemberSession, error)
	// Refresh trades a refresh token of the same site for a new session. A
	// member the door no longer admits loses the session. A token another
	// request traded a moment ago answers ErrConflict: the session goes on
	// with the token that request got.
	Refresh(ctx context.Context, door MemberDoor, refreshToken string) (*MemberSession, error)
	// SignOut ends every session of the member who holds refreshToken at
	// site. A token that names no session there ends nothing and is no error.
	SignOut(ctx context.Context, site, refreshToken string) error

	// SetPassword replaces a member's password and ends every session. A
	// password the engine's policy refuses answers a *PasswordViolation, and
	// an account that is no member answers ErrNotFound.
	//
	// SetPassword and SetState open a transaction as CreateTenantAccount of
	// TenantAccountStore does, under the same condition.
	SetPassword(ctx context.Context, userID uuid.UUID, password string) error
	// SetState disables or enables a member's account. Disabling ends every
	// session. An account that is no member answers ErrNotFound, and enabling
	// one whose erasure is pending answers ErrConflict.
	SetState(ctx context.Context, userID uuid.UUID, disabled bool) error
}

// MemberDoor is where a member signs in.
type MemberDoor struct {
	// Site is the id of the site. The session, its challenge and its refresh
	// token are worth nothing at another one.
	Site string
	// Admit reports whether the account may sign in to Site. The engine asks
	// it before it compares a password or a code, and again at each refresh.
	// It is also asked about an id no account holds, so that an unknown
	// address costs what a known one does. It has to do the same work for
	// every id.
	Admit func(ctx context.Context, userID uuid.UUID) (bool, error)
	// VisitorAddress is the IP address of the person signing in, as the
	// site's own server saw it. Wrong passwords lock out the network they came
	// from, and the address is kept with the sign-in as a staff sign-in's is.
	// Empty, or no IP address, counts every visitor of the tenant as one
	// network, and one visitor can then lock a member out for all.
	VisitorAddress string
}

// MemberSession is what a sign-in yields: a session, or the challenge that
// stands before one. ChallengeToken is set for a challenge, and then Token and
// RefreshToken are empty.
type MemberSession struct {
	// Token is the member's token for the routes that declare
	// RouteDecl.Members. It lives ExpiresIn seconds.
	Token     string
	ExpiresIn int64
	// RefreshToken is empty when the engine could not store one.
	RefreshToken string

	ChallengeToken string
	// MFAMethods lists what completes the challenge.
	MFAMethods []string
}

// ErrMemberRefused is the refusal of a member's sign-in, second factor or
// refresh. It wraps ErrUnauth.
var ErrMemberRefused = fmt.Errorf("member session refused: %w", ErrUnauth)

// MemberSessionsProvider is implemented by the engine host. ScopedHost
// forwards it to a plugin granted CapMemberSession and answers ErrCapDenied to
// every other. Ask it for each request rather than keeping the answer: until
// the engine has built its sign-in handlers it answers an error that wraps
// ErrServiceUnavailable.
type MemberSessionsProvider interface {
	MemberSessions() (MemberSessions, error)
}
