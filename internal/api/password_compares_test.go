package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/i18n"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// heldVerifier stands in for the password hash. Each compare reports that it
// started, then waits until the test lets every compare finish, and answers
// as a wrong password.
type heldVerifier struct {
	started chan string
	finish  chan struct{}
}

func newHeldVerifier(n int) *heldVerifier {
	return &heldVerifier{started: make(chan string, n), finish: make(chan struct{})}
}

func (v *heldVerifier) VerifyPassword(_, hash, _ string) error {
	v.started <- hash
	<-v.finish
	return errors.New("wrong password")
}

// patientCompares gives the engine, for one test, a bound that waits as long
// as the test runs. It is for a test whose subject is not capacity but that
// sends more compares at once than the host's CPUs hash within the wait. The
// test must not run in parallel with another.
func patientCompares(t *testing.T) {
	t.Helper()
	prev := passwordCompares
	passwordCompares = newCompareBound(runtime.GOMAXPROCS(0), time.Minute, hashVerifier{})
	t.Cleanup(func() { passwordCompares = prev })
}

// keepScope is a tenancy that changes nothing on the connection. The test
// is about whether the connection is held, not what scope it carries.
type keepScope struct{}

func (keepScope) Apply(context.Context, *sql.Conn) error { return nil }
func (keepScope) Reset(context.Context, *sql.Conn) error { return nil }

// refusingLockout answers every attempt as one past the limit.
type refusingLockout struct{}

func (refusingLockout) ReserveAttempt(context.Context, uuid.UUID, int) (Reservation, bool, error) {
	return Reservation{Count: 99}, false, nil
}

func (refusingLockout) ReleaseAttempt(context.Context, uuid.UUID, Reservation) error { return nil }

var signInPaths = []struct {
	name string
	path string
	call func(*AuthHandler, http.ResponseWriter, *http.Request)
}{
	{"admin login", "/api/admin/auth/login", func(h *AuthHandler, w http.ResponseWriter, r *http.Request) { h.Login(w, r) }},
	{"api token", "/api/v1/auth/token", func(h *AuthHandler, w http.ResponseWriter, r *http.Request) { h.Token(w, r) }},
}

// A sign-in waiting for its compare must hold no pool connection. A request
// on the content API carries a tenant connection that its first query takes
// and keeps until the handler returns, so an account read on it holds a
// connection through the compare, and enough waiting sign-ins hold the pool.
func TestPasswordCompare_WaitingSignInsHoldNoConnection(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	dialects := map[string]func(*testing.T) db.DB{
		"postgres": testdb.Postgres,
		"mysql":    testdb.MySQL,
		"mssql":    testdb.MSSQL,
	}
	for name, open := range dialects {
		t.Run(name, func(t *testing.T) {
			if !testdb.ShouldTest(name) {
				t.Skipf("%s not selected", name)
			}
			pool := open(t)
			users := db.NewUserStore(pool)
			if _, err := users.Create(context.Background(), "held@test.com", "x", []string{"editor"}, "default"); err != nil {
				t.Fatalf("create user: %v", err)
			}
			for _, tc := range signInPaths {
				t.Run(tc.name, func(t *testing.T) {
					const inFlight = 4
					v := newHeldVerifier(inFlight)
					h := NewAuthHandler(users, nil, pool, "secret", 3600, false)
					h.compares = newCompareBound(inFlight, time.Minute, v)

					before := pool.SQLDB().Stats().InUse
					conns := make([]*db.LazyTenantConn, inFlight)
					var wg sync.WaitGroup
					for i := range inFlight {
						conns[i] = db.NewLazyTenantConn(pool.SQLDB(), keepScope{})
						req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(makeLoginBody("held@test.com", "not-the-password")))
						req.Header.Set("Content-Type", "application/json")
						req.RemoteAddr = fmt.Sprintf("192.0.2.%d:4000", i+1)
						req = req.WithContext(db.WithLazyTenantConn(req.Context(), conns[i]))
						wg.Go(func() { tc.call(h, httptest.NewRecorder(), req) })
					}
					deadline := time.After(30 * time.Second)
					for range inFlight {
						select {
						case <-v.started:
						case <-deadline:
							t.Fatal("the sign-ins never reached the compare")
						}
					}
					held := pool.SQLDB().Stats().InUse - before
					close(v.finish)
					wg.Wait()
					for _, lc := range conns {
						if c := lc.Acquired(); c != nil {
							_ = c.Close()
						}
					}
					if held != 0 {
						t.Fatalf("%d sign-ins waiting for their compare held %d pool connections, want 0", inFlight, held)
					}
				})
			}
		})
	}
}

// Every sign-in answer runs a compare: the real one, and the decoy for an
// address that cannot be stored, an unknown address and a locked account.
// Each takes the one bound, so with the bound full each is refused alike
// after the wait, and the refusal says nothing about the account.
func TestPasswordCompare_EveryAnswerTakesTheBound(t *testing.T) {
	t.Parallel()

	user := &domain.User{ID: uuid.New(), Email: "known@test.com", PasswordHash: auth.DummyBcryptHash}
	cases := []struct {
		name    string
		email   string
		lockout LockoutChecker
		decoy   bool
	}{
		{"known account", "known@test.com", nil, false},
		{"unknown address", "nobody@test.com", nil, true},
		{"address with a control character", "known\x01@test.com", nil, true},
		{"locked account", "known@test.com", refusingLockout{}, true},
	}
	for _, path := range signInPaths {
		for _, tc := range cases {
			t.Run(path.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				newHandler := func(v passwordVerifier, wait time.Duration) *AuthHandler {
					users := &fakeUserStore{byEmail: map[string]*domain.User{"known@test.com": user}}
					h := NewAuthHandler(users, nil, nil, "secret", 3600, false)
					if tc.lockout != nil {
						h.WithLockoutChecker(tc.lockout)
					}
					h.compares = newCompareBound(1, wait, v)
					return h
				}
				signIn := func(h *AuthHandler) *httptest.ResponseRecorder {
					req := httptest.NewRequest(http.MethodPost, path.path, strings.NewReader(makeLoginBody(tc.email, "not-the-password")))
					req.Header.Set("Content-Type", "application/json")
					rr := httptest.NewRecorder()
					path.call(h, rr, req)
					return rr
				}

				// A free slot: the compare runs, against the decoy where there
				// is no stored hash to check.
				v := newHeldVerifier(1)
				close(v.finish)
				if rr := signIn(newHandler(v, time.Second)); rr.Code != http.StatusUnauthorized {
					t.Fatalf("status %d with a free slot, want 401", rr.Code)
				}
				select {
				case hash := <-v.started:
					if tc.decoy && hash != auth.DecoyHash("bcrypt") {
						t.Fatalf("compared against %q, want the decoy hash", hash)
					}
				default:
					t.Fatal("the answer ran no compare through the bound")
				}

				// A full bound: the answer is refused once the wait has passed.
				const wait = 30 * time.Millisecond
				h := newHandler(v, wait)
				h.compares.slots <- struct{}{}
				start := time.Now()
				rr := signIn(h)
				elapsed := time.Since(start)
				if rr.Code != http.StatusServiceUnavailable {
					t.Fatalf("status %d with the bound full, want 503", rr.Code)
				}
				if got := rr.Header().Get("Retry-After"); got != compareRetryAfter {
					t.Fatalf("Retry-After %q, want %q", got, compareRetryAfter)
				}
				if !strings.Contains(rr.Body.String(), string(i18n.CodeSignInBusy)) {
					t.Fatalf("body %s does not carry %s", rr.Body.String(), i18n.CodeSignInBusy)
				}
				if elapsed < wait || elapsed > wait+time.Second {
					t.Fatalf("refused after %v, want after the %v wait and well under a second past it", elapsed, wait)
				}
			})
		}
	}
}

// A step-up's password compare takes the same bound. A refusal for capacity
// checked no password, so it answers 503 and gives the attempt back.
func TestPasswordCompare_StepUpTakesTheBound(t *testing.T) {
	t.Parallel()

	user := &domain.User{ID: uuid.New(), Email: "known@test.com", PasswordHash: auth.DummyBcryptHash}
	lockout := NewInMemoryLockout(0, 0)
	h := NewAuthHandler(&fakeUserStore{}, nil, nil, "secret", 3600, false)
	h.WithLockoutChecker(lockout)
	h.compares = newCompareBound(1, 10*time.Millisecond, newHeldVerifier(1))
	h.compares.slots <- struct{}{}

	req := httptest.NewRequest(http.MethodPost, "/api/admin/tokens", nil)
	for range h.MaxFailedAttempts + 1 {
		if status, _ := h.stepUpPassword(req, user, "not-the-password"); status != http.StatusServiceUnavailable {
			t.Fatalf("step-up answered %d with the bound full, want 503", status)
		}
	}
}
