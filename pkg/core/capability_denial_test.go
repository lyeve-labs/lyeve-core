package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// A denied capability hands the plugin a stub whose return value is
// indistinguishable from the real thing. These tests pin the log line that is
// the only evidence the call did nothing.

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// capturingHost is a stubHost whose Logger writes structured records into buf.
type capturingHost struct {
	*stubHost
	buf *lockedBuffer
}

func newCapturingHost() *capturingHost {
	return &capturingHost{stubHost: &stubHost{}, buf: &lockedBuffer{}}
}

func (h *capturingHost) Logger(ctx context.Context) *slog.Logger {
	return slog.New(slog.NewJSONHandler(h.buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

type logRecord map[string]any

// denialRecords returns every "plugin capability denied" record the host logged.
func denialRecords(t *testing.T, h *capturingHost) []logRecord {
	t.Helper()
	var out []logRecord
	for _, line := range bytes.Split([]byte(h.buf.String()), []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var rec logRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("log line is not JSON: %s (%v)", line, err)
		}
		if rec["msg"] == "plugin capability denied" {
			out = append(out, rec)
		}
	}
	return out
}

func requireOneDenial(t *testing.T, h *capturingHost) logRecord {
	t.Helper()
	recs := denialRecords(t, h)
	if len(recs) != 1 {
		t.Fatalf("want exactly 1 denial log record, got %d: %q", len(recs), h.buf.String())
	}
	return recs[0]
}

func assertField(t *testing.T, rec logRecord, key, want string) {
	t.Helper()
	if got, _ := rec[key].(string); got != want {
		t.Errorf("denial log field %q = %q, want %q", key, got, want)
	}
}

func TestScopedHost_DeniedHookSubscribe_IsLogged(t *testing.T) {
	h := newCapturingHost()
	sh := NewScopedHost(h, "graphql", 0)

	sub := sh.Hooks().Subscribe("article", AfterCreate, func(context.Context, Event) error { return nil })
	if sub == nil {
		t.Fatal("Subscribe must still return a Subscription")
	}

	rec := requireOneDenial(t, h)
	assertField(t, rec, "plugin", "graphql")
	assertField(t, rec, "op", "Hooks.Subscribe")
	assertField(t, rec, "capability", "CapHooks")
	assertField(t, rec, "target", "article:after_create")
	if rec["level"] != "WARN" {
		t.Errorf("denial must log at WARN, got %v", rec["level"])
	}
}

func TestScopedHost_DeniedSystemEventSubscribe_IsLogged(t *testing.T) {
	h := newCapturingHost()
	sh := NewScopedHost(h, "graphql", 0)

	sh.Hooks().On("plugin.reloaded", func(context.Context, HookEvent) error { return nil })

	rec := requireOneDenial(t, h)
	assertField(t, rec, "op", "Hooks.On")
	assertField(t, rec, "capability", "CapHooks")
	assertField(t, rec, "target", "plugin.reloaded")
}

// A gated plugin rebuilds its handlers from this event and the engine
// re-collects routes straight after, expecting the rebuild to have happened,
// so the event reaches a plugin that holds no CapHooks.
func TestScopedHost_LicenseChangedReachesAPluginWithoutHooks(t *testing.T) {
	h := newCapturingHost()
	sh := NewScopedHost(h, "oauth", 0)

	sub := sh.Hooks().On(EventLicenseChanged, func(context.Context, HookEvent) error { return nil })

	if recs := denialRecords(t, h); len(recs) != 0 {
		t.Fatalf("license notification logged %d denial(s), want 0", len(recs))
	}
	if _, denied := sub.(deniedSubscription); denied {
		t.Fatal("subscription is the denied stub; it never reached the real bus")
	}
}

func TestScopedHost_DeniedPublish_IsLogged(t *testing.T) {
	h := newCapturingHost()
	sh := NewScopedHost(h, "content", 0)

	if err := sh.HookPublisher().Publish(context.Background(), Event{Type: AfterCreate}); err == nil {
		t.Error("denied Publish must still return an error")
	}

	rec := requireOneDenial(t, h)
	assertField(t, rec, "op", "HookPublisher.Publish")
	assertField(t, rec, "capability", "CapHooks")
}

// A plugin that follows the canonical Start() pattern nil-checks MigrationDB
// and skips its migrations, so the denial surfaces much later as a missing
// table. The log line is what ties the two together.
func TestScopedHost_DeniedMigrationDB_IsLogged(t *testing.T) {
	h := newCapturingHost()
	sh := NewScopedHost(h, "widgets", CapDBRead)

	if sh.MigrationDB() != nil {
		t.Fatal("MigrationDB must stay nil without CapRawDB")
	}

	rec := requireOneDenial(t, h)
	assertField(t, rec, "op", "MigrationDB")
	assertField(t, rec, "capability", "CapRawDB")
}

func TestScopedHost_DeniedRawDB_IsLogged(t *testing.T) {
	h := newCapturingHost()
	sh := NewScopedHost(h, "widgets", CapDBRead)

	if sh.RawDB() != nil {
		t.Fatal("RawDB must stay nil without CapRawDB")
	}

	rec := requireOneDenial(t, h)
	assertField(t, rec, "op", "RawDB")
	assertField(t, rec, "capability", "CapRawDB")
}

// EngineDBConn hands out a connection on the engine's own database, carrying
// no DML guard and no tenant scoping. That is the reach CapRawDB buys, so it
// costs the same capability as RawDB and MigrationDB.
func TestScopedHost_DeniedEngineDBConn_IsLogged(t *testing.T) {
	h := newCapturingHost()
	sh := NewScopedHost(h, "widgets", CapDBRead)

	conn, err := sh.EngineDBConn(context.Background())
	if conn != nil {
		t.Fatal("EngineDBConn must hand out no connection without CapRawDB")
	}
	if !errors.Is(err, ErrCapDenied) {
		t.Fatalf("err = %v, want ErrCapDenied", err)
	}

	rec := requireOneDenial(t, h)
	assertField(t, rec, "op", "EngineDBConn")
	assertField(t, rec, "capability", "CapRawDB")
}

func TestScopedHost_DeniedSecretConfig_IsLogged(t *testing.T) {
	h := newCapturingHost()
	h.cfg = &stubConfig{vals: map[string]string{"smtp_pass": "hunter2"}}
	sh := NewScopedHost(h, "mailer", CapDBRead)

	if got := sh.Config().String("smtp_pass"); got != "" {
		t.Fatalf("secret must read empty without CapConfigSecret, got %q", got)
	}

	rec := requireOneDenial(t, h)
	assertField(t, rec, "op", "Config.String")
	assertField(t, rec, "capability", "CapConfigSecret")
	assertField(t, rec, "target", "smtp_pass")
}

// QueryRow returns a nil error, so the denial would otherwise only appear when
// the caller scans.
func TestScopedHost_DeniedQueryRow_IsLogged(t *testing.T) {
	h := newCapturingHost()
	sh := NewScopedHost(h, "analytics", 0)

	row, err := sh.Querier(context.Background()).QueryRow(context.Background(), "SELECT 1")
	if err != nil {
		t.Fatalf("QueryRow error contract changed: %v", err)
	}
	if row == nil {
		t.Fatal("QueryRow must still return a Row")
	}

	rec := requireOneDenial(t, h)
	assertField(t, rec, "op", "Querier.QueryRow")
	assertField(t, rec, "capability", "CapDBRead")
}

// A denial on a per-request path must not flood the log, but a second distinct
// target must still be reported.
func TestScopedHost_DenialLog_OncePerTarget(t *testing.T) {
	h := newCapturingHost()
	sh := NewScopedHost(h, "graphql", 0)

	handler := func(context.Context, Event) error { return nil }
	for range 5 {
		sh.Hooks().Subscribe("article", AfterCreate, handler)
	}
	if got := len(denialRecords(t, h)); got != 1 {
		t.Fatalf("repeat subscription to one topic logged %d times, want 1", got)
	}

	sh.Hooks().Subscribe("page", AfterUpdate, handler)
	if got := len(denialRecords(t, h)); got != 2 {
		t.Fatalf("second topic logged %d records in total, want 2", got)
	}
}

func TestScopedHost_GrantedCapability_LogsNothing(t *testing.T) {
	h := newCapturingHost()
	h.cfg = &stubConfig{vals: map[string]string{"smtp_pass": "hunter2"}}
	sh := NewScopedHost(h, "webhook", CapAll)

	sh.Hooks().Subscribe("article", AfterCreate, func(context.Context, Event) error { return nil })
	sh.Hooks().On("license.changed", func(context.Context, HookEvent) error { return nil })
	_ = sh.HookPublisher().Publish(context.Background(), Event{Type: AfterCreate})
	_ = sh.MigrationDB()
	_ = sh.RawDB()
	_ = sh.Config().String("smtp_pass")

	if recs := denialRecords(t, h); len(recs) != 0 {
		t.Fatalf("granted capabilities logged %d denials: %q", len(recs), h.buf.String())
	}
}

// A plugin cannot see the unexported denied stubs from its own repo, and
// Capabilities() reports license features rather than plugin capabilities.
// CapabilityChecker is the supported way to refuse to start.
func TestScopedHost_HasCapability_ReportsDenial(t *testing.T) {
	sh := NewScopedHost(&stubHost{}, "graphql", CapDBRead|CapRoutes)

	var host Host = sh
	cc, ok := host.(CapabilityChecker)
	if !ok {
		t.Fatal("ScopedHost must satisfy CapabilityChecker through the Host interface")
	}
	if cc.HasCapability(CapHooks) {
		t.Error("HasCapability(CapHooks) must be false when the grant is absent")
	}
	if !cc.HasCapability(CapDBRead) {
		t.Error("HasCapability(CapDBRead) must be true when the grant is held")
	}
	if !cc.HasCapability(CapRoutes) {
		t.Error("HasCapability(CapRoutes) must be true when the grant is held")
	}
}

// signingHost is a capturingHost that signs sessions the way the engine does,
// and counts the sessions it signed.
type signingHost struct {
	*capturingHost
	signed int
}

func (h *signingHost) SignSessionToken(context.Context, uuid.UUID, string, []string) (string, error) {
	h.signed++
	return "session-token", nil
}

// A signed session is a sign-in as the account it names, so a plugin holding
// every grant but the signing one still gets no session.
func TestScopedHost_DeniedSignSessionToken_IsLogged(t *testing.T) {
	h := &signingHost{capturingHost: newCapturingHost()}
	sh := NewScopedHost(h, "webhook", CapDBWrite|CapRawDB|CapRoutes|CapConfigSecret|CapHooks)

	tok, err := sh.SignSessionToken(context.Background(), uuid.New(), "admin@example.com", []string{"super_admin"})
	if !errors.Is(err, ErrCapDenied) {
		t.Fatalf("err = %v, want ErrCapDenied", err)
	}
	if tok != "" || h.signed != 0 {
		t.Fatalf("the engine signed %d session(s) for a plugin without the grant, token %q", h.signed, tok)
	}

	rec := requireOneDenial(t, h.capturingHost)
	assertField(t, rec, "op", "SignSessionToken")
	assertField(t, rec, "capability", "CapSessionSign")
}

func TestScopedHost_GrantedSignSessionToken_Signs(t *testing.T) {
	h := &signingHost{capturingHost: newCapturingHost()}
	sh := NewScopedHost(h, "oauth", CapDBWrite|CapRoutes|CapSessionSign)

	tok, err := sh.SignSessionToken(context.Background(), uuid.New(), "user@example.com", nil)
	if err != nil || tok != "session-token" || h.signed != 1 {
		t.Fatalf("token %q, err %v, signed %d: want the engine's token, signed once", tok, err, h.signed)
	}
	if recs := denialRecords(t, h.capturingHost); len(recs) != 0 {
		t.Fatalf("a granted signing logged %d denial(s)", len(recs))
	}
}

func (h *signingHost) MFAChallengeAccount(context.Context, string) (MFAChallengeAccount, error) {
	return MFAChallengeAccount{Email: "user@example.com"}, nil
}

func (h *signingHost) CompleteMFAChallenge(context.Context, string) (string, error) {
	h.signed++
	return "session-token", nil
}

// Completing a challenge signs a session, so it takes the signing grant.
func TestScopedHost_MFAChallengeCompletionNeedsTheSigningGrant(t *testing.T) {
	h := &signingHost{capturingHost: newCapturingHost()}
	denied := NewScopedHost(h, "webhook", CapDBWrite|CapRawDB|CapRoutes|CapConfigSecret|CapHooks)
	if _, err := denied.MFAChallengeAccount(context.Background(), "challenge"); !errors.Is(err, ErrCapDenied) {
		t.Fatalf("MFAChallengeAccount err = %v, want ErrCapDenied", err)
	}
	if tok, err := denied.CompleteMFAChallenge(context.Background(), "challenge"); !errors.Is(err, ErrCapDenied) || tok != "" || h.signed != 0 {
		t.Fatalf("CompleteMFAChallenge token %q, err %v, signed %d: want a denial", tok, err, h.signed)
	}

	granted := NewScopedHost(h, "mfa", CapDBWrite|CapRoutes|CapSessionSign)
	if a, err := granted.MFAChallengeAccount(context.Background(), "challenge"); err != nil || a.Email != "user@example.com" {
		t.Fatalf("MFAChallengeAccount %+v, err %v: want the engine's answer", a, err)
	}
	if tok, err := granted.CompleteMFAChallenge(context.Background(), "challenge"); err != nil || tok != "session-token" || h.signed != 1 {
		t.Fatalf("CompleteMFAChallenge token %q, err %v, signed %d: want the engine's token, signed once", tok, err, h.signed)
	}
}

func (h *signingHost) CheckStepUp(*http.Request, string, string) error {
	h.signed++
	return nil
}

// A step-up check counts its wrong answers against the lockouts of the
// account the request's claims name, and a plugin can set those claims, so
// it takes its own grant. Holding every other grant is not enough.
func TestScopedHost_CheckStepUpNeedsTheStepUpGrant(t *testing.T) {
	h := &signingHost{capturingHost: newCapturingHost()}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/plugin-route", nil)
	denied := NewScopedHost(h, "webhook", CapAll&^CapStepUp)
	if err := denied.CheckStepUp(r, StepUpPassword, "secret"); !errors.Is(err, ErrCapDenied) || h.signed != 0 {
		t.Fatalf("CheckStepUp err = %v, checked %d: want a denial before any check", err, h.signed)
	}
	rec := requireOneDenial(t, h.capturingHost)
	assertField(t, rec, "op", "CheckStepUp")
	assertField(t, rec, "capability", "CapStepUp")

	granted := NewScopedHost(h, "analytics", CapDBWrite|CapRoutes|CapStepUp)
	if err := granted.CheckStepUp(r, StepUpPassword, "secret"); err != nil || h.signed != 1 {
		t.Fatalf("CheckStepUp err = %v, checked %d: want the engine's answer, checked once", err, h.signed)
	}
}

// memberHost offers the member sessions the way the engine does.
type memberHost struct {
	*capturingHost
	asked int
}

func (h *memberHost) MemberSessions() (MemberSessions, error) {
	h.asked++
	return nil, nil
}

// The member sessions sign in any member of a tenant and set their passwords,
// so they take a grant of their own. Holding every other grant is not enough,
// and a host that has none to offer is an outage.
func TestScopedHost_MemberSessionsNeedTheirGrant(t *testing.T) {
	h := &memberHost{capturingHost: newCapturingHost()}
	denied := NewScopedHost(h, "webhook", CapAll&^CapMemberSession)
	if _, err := denied.MemberSessions(); !errors.Is(err, ErrCapDenied) || h.asked != 0 {
		t.Fatalf("MemberSessions err = %v, asked %d: want a denial before the engine is asked", err, h.asked)
	}
	rec := requireOneDenial(t, h.capturingHost)
	assertField(t, rec, "op", "MemberSessions")
	assertField(t, rec, "capability", "CapMemberSession")

	granted := NewScopedHost(h, "site", CapRoutes|CapMemberSession)
	if _, err := granted.MemberSessions(); err != nil || h.asked != 1 {
		t.Fatalf("MemberSessions err = %v, asked %d: want the engine's answer, asked once", err, h.asked)
	}
	if s, err := NewScopedHost(newCapturingHost(), "site", CapMemberSession).MemberSessions(); s != nil || !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("MemberSessions on a host without them = %v, %v: want an outage", s, err)
	}
}

// organizationHost offers an organization source the way the engine does.
type organizationHost struct {
	*capturingHost
	src OrganizationSource
}

func (h *organizationHost) OrganizationSource() OrganizationSource { return h.src }

// Join gives an account the rows of an organization, so a plugin without the
// members' grant is handed no source.
func TestScopedHost_OrganizationSourceNeedsTheMemberGrant(t *testing.T) {
	h := &organizationHost{capturingHost: newCapturingHost(), src: &organizationBook{}}
	if src := NewScopedHost(h, "webhook", CapAll&^CapMemberSession).OrganizationSource(); src != nil {
		t.Fatalf("OrganizationSource = %v, want none without the grant", src)
	}
	rec := requireOneDenial(t, h.capturingHost)
	assertField(t, rec, "op", "OrganizationSource")
	assertField(t, rec, "capability", "CapMemberSession")

	if src := NewScopedHost(h, "site", CapMemberSession).OrganizationSource(); src != h.src {
		t.Fatalf("OrganizationSource = %v, want the engine's", src)
	}
	if src := NewScopedHost(newCapturingHost(), "site", CapMemberSession).OrganizationSource(); src != nil {
		t.Fatalf("OrganizationSource on a host with none = %v, want nil", src)
	}
}

// rolesReadingHost answers every account as an editor in every tenant.
type rolesReadingHost struct {
	*capturingHost
	reads int
}

func (h *rolesReadingHost) TenantRoles(context.Context, uuid.UUID, string) ([]string, error) {
	h.reads++
	return []string{"editor"}, nil
}

// TenantRoles answers who may act where for every account on the install,
// so it takes its own grant. Holding every other grant is not enough, and a
// host that cannot answer is an outage rather than an empty answer.
func TestScopedHost_TenantRolesNeedsItsGrant(t *testing.T) {
	h := &rolesReadingHost{capturingHost: newCapturingHost()}
	denied := NewScopedHost(h, "webhook", CapAll&^CapTenantRoles)
	if roles, err := denied.TenantRoles(context.Background(), uuid.New(), "acme"); !errors.Is(err, ErrCapDenied) || roles != nil || h.reads != 0 {
		t.Fatalf("TenantRoles roles %v, err %v, read %d: want a denial before any read", roles, err, h.reads)
	}
	rec := requireOneDenial(t, h.capturingHost)
	assertField(t, rec, "op", "TenantRoles")
	assertField(t, rec, "capability", "CapTenantRoles")

	granted := NewScopedHost(h, "publisher", CapDBWrite|CapRoutes|CapTenantRoles)
	if roles, err := granted.TenantRoles(context.Background(), uuid.New(), "acme"); err != nil || len(roles) != 1 || h.reads != 1 {
		t.Fatalf("TenantRoles roles %v, err %v, read %d: want the engine's answer, read once", roles, err, h.reads)
	}

	bare := NewScopedHost(newCapturingHost(), "publisher", CapTenantRoles)
	if roles, err := bare.TenantRoles(context.Background(), uuid.New(), "acme"); !errors.Is(err, ErrServiceUnavailable) || roles != nil {
		t.Fatalf("TenantRoles on a host without a reader: roles %v, err %v, want an outage", roles, err)
	}
}

// revokingHost removes three passkeys for every account, the way the engine
// host does through the plugin that stores them.
type revokingHost struct {
	*capturingHost
	asked int
}

func (h *revokingHost) RevokePasskeys(context.Context, uuid.UUID) (int, error) {
	h.asked++
	return 3, nil
}

// Removing every passkey of an account locks its owner out of a passkey
// sign-in, so it takes its own grant. Holding every other grant is not
// enough.
func TestScopedHost_RevokePasskeysNeedsTheRevokeGrant(t *testing.T) {
	h := &revokingHost{capturingHost: newCapturingHost()}
	denied := NewScopedHost(h, "webhook", CapAll&^CapPasskeyRevoke)
	if n, err := denied.RevokePasskeys(context.Background(), uuid.New()); !errors.Is(err, ErrCapDenied) || n != 0 || h.asked != 0 {
		t.Fatalf("RevokePasskeys = %d, %v, asked %d: want a denial before any removal", n, err, h.asked)
	}
	rec := requireOneDenial(t, h.capturingHost)
	assertField(t, rec, "op", "RevokePasskeys")
	assertField(t, rec, "capability", "CapPasskeyRevoke")

	granted := NewScopedHost(h, "password-reset", CapDBWrite|CapRoutes|CapPasskeyRevoke)
	if n, err := granted.RevokePasskeys(context.Background(), uuid.New()); err != nil || n != 3 || h.asked != 1 {
		t.Fatalf("RevokePasskeys = %d, %v, asked %d: want the engine's answer, asked once", n, err, h.asked)
	}

	unwired := NewScopedHost(newCapturingHost(), "password-reset", CapPasskeyRevoke)
	if _, err := unwired.RevokePasskeys(context.Background(), uuid.New()); !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("RevokePasskeys on a host without the role = %v, want an outage", err)
	}
}
