package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
)

// flightsLockout refuses every attempt and reports a check in flight that
// never settles, so a caller that waits for checks in flight asks it again
// until its bound runs out.
type flightsLockout struct {
	reserves atomic.Int64
}

func (l *flightsLockout) ReserveAttempt(context.Context, uuid.UUID, int) (Reservation, bool, error) {
	l.reserves.Add(1)
	return Reservation{Count: DefaultMaxFailedAttempts}, false, nil
}

func (l *flightsLockout) ReleaseAttempt(context.Context, uuid.UUID, Reservation) error { return nil }

func (l *flightsLockout) AddInFlight(context.Context, uuid.UUID, int) (int, error) { return 1, nil }

// A refused sign-in answers at once, even while the account has checks in
// flight. Only an account that exists has them, so a sign-in that waited for
// them would time an existing account apart from an unknown one.
func TestSignIn_RefusesAtOnceWithChecksInFlight(t *testing.T) {
	hash, err := auth.HashPassword("bcrypt", tokenTestPassword)
	require.NoError(t, err)
	store := &fakeUserStore{byEmail: map[string]*domain.User{
		"known@test.com": {ID: uuid.New(), Email: "known@test.com", PasswordHash: hash},
	}}
	doors := []struct {
		name  string
		path  string
		serve func(*AuthHandler) http.HandlerFunc
	}{
		{"login", "/api/admin/auth/login", func(h *AuthHandler) http.HandlerFunc { return h.Login }},
		{"token", "/api/v1/auth/token", func(h *AuthHandler) http.HandlerFunc { return h.Token }},
	}
	for _, door := range doors {
		t.Run(door.name, func(t *testing.T) {
			lockout := &flightsLockout{}
			h := NewAuthHandler(store, nil, nil, "secret", 3600, false)
			h.WithLockoutChecker(lockout)
			req := httptest.NewRequest(http.MethodPost, door.path, strings.NewReader(makeLoginBody("known@test.com", tokenTestPassword)))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			door.serve(h)(rr, req)

			assert.Equal(t, http.StatusUnauthorized, rr.Code)
			assert.Equal(t, int64(1), lockout.reserves.Load(), "a refused sign-in asked the lockout again")
		})
	}
}
