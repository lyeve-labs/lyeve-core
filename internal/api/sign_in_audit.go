package api

import (
	"bufio"
	"cmp"
	"context"
	"net"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/reqparse"
)

// signInAuditWait bounds how long a sign-in waits to hand its entry to the
// audit writer. A writer whose queue is full waits on the context it is
// given, and a sign-in must not stall behind it, so past this the entry is
// dropped and the writer logs the drop.
const signInAuditWait = 50 * time.Millisecond

// Sign-in audit actions. Every sign-in method files under these three names
// and states its method in the entry, so one filter reads all sign-ins.
const (
	auditActionSignIn            = "auth.login"
	auditActionSignInMFARequired = "auth.login.mfa_required"
	auditActionSignInRefused     = "auth.login.refused"
)

// signInAttempt watches one sign-in request for its audit entry. It keeps
// the status the handler answered with, and the handler fills in what it
// learned about the account on the way. Watching the status rather than
// recording at every return keeps a refusal from going unrecorded when a
// new return is added.
type signInAttempt struct {
	http.ResponseWriter
	status int
	step   string
	// method is how the person proved who they are, "password" when empty.
	method string
	// site is the built site a member signs in to, empty for staff.
	site string
	// email is the address as typed. It names the attempt by its digest when
	// no account matched.
	email   string
	account uuid.UUID
	// tenant is the account's tenant, and the session's once one is issued.
	tenant string
	issued bool
}

func (a *signInAttempt) WriteHeader(code int) {
	if a.status == 0 {
		a.status = code
	}
	a.ResponseWriter.WriteHeader(code)
}

func (a *signInAttempt) Write(b []byte) (int, error) {
	if a.status == 0 {
		a.status = http.StatusOK
	}
	return a.ResponseWriter.Write(b)
}

func (a *signInAttempt) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// Flush passes a streaming response through.
func (a *signInAttempt) Flush() {
	if f, ok := a.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack hands the connection to a handler that wants to take it over. A
// sign-in route is served over a real connection like any other, so a
// wrapper that swallowed this would make an upgrade fail on the sign-in
// routes and work everywhere else.
func (a *signInAttempt) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := a.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return h.Hijack()
}

// Compile-time check that signInAttempt keeps http.Flusher and http.Hijacker,
// so a wrapper that drops one fails to build instead of failing at run time.
var (
	_ http.Flusher  = (*signInAttempt)(nil)
	_ http.Hijacker = (*signInAttempt)(nil)
)

// watchSignIn wraps w for a sign-in at the given step, "password" or
// "second_factor". The caller defers auditSignIn with the result.
func watchSignIn(w http.ResponseWriter, step string) *signInAttempt {
	return &signInAttempt{ResponseWriter: w, step: step}
}

// auditSignIn records the attempt's outcome. A request that named neither an
// account nor an address, such as a body that did not parse, is not a
// sign-in attempt and records nothing.
func (h *AuthHandler) auditSignIn(r *http.Request, a *signInAttempt) {
	h.recordSignIn(r.Context(), a, reqparse.RemoteIP(r), r.UserAgent())
}

// recordSignIn is auditSignIn for a sign-in that arrives without its request.
func (h *AuthHandler) recordSignIn(ctx context.Context, a *signInAttempt, ip, userAgent string) {
	if h.host == nil || (a.account == uuid.Nil && a.email == "") {
		return
	}
	action := auditActionSignInRefused
	switch {
	case a.issued:
		action = auditActionSignIn
	case a.status == http.StatusOK:
		action = auditActionSignInMFARequired
	}
	after := map[string]any{"method": cmp.Or(a.method, "password"), "step": a.step, "status": a.status}
	if a.site != "" {
		after["site"] = a.site
	}
	resourceID := ""
	if a.account != uuid.Nil {
		resourceID = a.account.String()
	} else {
		after["subject_digest"] = compliance.SubjectDigest(core.NormalizeEmail(a.email))
	}

	ctx, cancel := context.WithTimeout(ctx, signInAuditWait)
	defer cancel()
	if a.tenant != "" {
		ctx = core.WithTenantID(ctx, a.tenant)
	}
	// The password proved who is acting, so the account is the actor. A
	// refused attempt proved nothing and has none, and a session the request
	// arrived with is not who made it.
	var actor *core.AuthClaims
	if action != auditActionSignInRefused {
		actor = &core.AuthClaims{UserID: resourceID, TenantID: a.tenant}
	}
	ctx = context.WithValue(ctx, core.ClaimsKey, actor)
	compliance.RecordAuditWithState(ctx, h.host, action, "user", resourceID, ip, userAgent, nil, after)
}
