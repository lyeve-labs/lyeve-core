package api

import (
	"context"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// algoRecorder keeps the algorithm each failed password names.
type algoRecorder struct {
	mu    *sync.Mutex
	algos map[string][]string
}

func (a algoRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (a algoRecorder) WithAttrs([]slog.Attr) slog.Handler       { return a }
func (a algoRecorder) WithGroup(string) slog.Handler            { return a }

func (a algoRecorder) Handle(_ context.Context, r slog.Record) error {
	if !strings.Contains(r.Message, "password did not verify") {
		return nil
	}
	var user, algo string
	r.Attrs(func(at slog.Attr) bool {
		switch at.Key {
		case "user_id":
			user = at.Value.String()
		case "algo":
			algo = at.Value.String()
		}
		return true
	})
	a.mu.Lock()
	a.algos[user] = append(a.algos[user], algo)
	a.mu.Unlock()
	return nil
}

// Each router's sign-in is built with the configured password hash
// algorithm. The decoy an unknown or locked address is compared against
// comes from that setting, so on an install that hashes with argon2id a
// handler built without it compares those addresses with bcrypt, and answers
// them at a different speed than a real account. The line a failed password
// writes names the algorithm the handler holds.
func TestRouters_SignInUsesTheConfiguredHashAlgo(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	pool := testdb.Postgres(t)
	cfg := testConfig()
	cfg.PasswordHashAlgo = "argon2id"
	admin, err := NewAdminRouter(pool, cfg, WithLifetime(testLifetime(t)))
	require.NoError(t, err)
	api, err := NewAPIRouter(pool, cfg, nil, WithLifetime(testLifetime(t)))
	require.NoError(t, err)

	hash, err := auth.HashPassword("argon2id", "correct-horse-battery-staple")
	require.NoError(t, err)
	user, err := db.NewUserStore(pool).Create(context.Background(), "algo@test.com", hash, []string{"editor"}, "default")
	require.NoError(t, err)

	var mu sync.Mutex
	rec := algoRecorder{mu: &mu, algos: map[string][]string{}}
	prev, logOut, logFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(rec))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(logOut)
		log.SetFlags(logFlags)
	})

	for _, tc := range []struct {
		name   string
		router http.Handler
		path   string
	}{
		{"admin login", admin, "/api/admin/auth/login"},
		{"api token", api, "/api/v1/auth/token"},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(makeLoginBody("algo@test.com", "not-the-password")))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		tc.router.ServeHTTP(w, req)
		require.Equal(t, http.StatusUnauthorized, w.Code, "%s: %s", tc.name, w.Body.String())

		mu.Lock()
		got := rec.algos[user.ID.String()]
		rec.algos[user.ID.String()] = nil
		mu.Unlock()
		require.Equal(t, []string{"argon2id"}, got, "%s compared with the wrong algorithm", tc.name)
	}
}
