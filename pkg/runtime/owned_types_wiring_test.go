package runtime

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// everyActionAllowed is rules that grant every action and know nothing of
// rows.
type everyActionAllowed struct{}

func (everyActionAllowed) Allowed(context.Context, []string, string, string) (bool, error) {
	return true, nil
}

// ownedTypesChild marks the process that runs the boot below.
const ownedTypesChild = "LYEVE_TEST_OWNED_TYPES_CHILD"

// The shared content check reads whether a type keeps an owner from the
// engine's registry, and only the runtime joins the two. Every other test
// registers its own source, so this is the one that fails when a boot stops
// registering it. No plugin here registers a registry, and an engine that
// cannot say whether a type has owners refuses rather than guessing.
func TestRun_ReadsOwnedTypesFromTheEnginesRegistry(t *testing.T) {
	if !testdb.ShouldTest("postgres") {
		t.Skip("postgres not selected")
	}
	// A database boot registers process-wide providers that a second boot in
	// one process registers again, so this boot runs in a process of its own.
	if os.Getenv(ownedTypesChild) == "" {
		cmd := exec.Command(os.Args[0],
			"-test.run=^TestRun_ReadsOwnedTypesFromTheEnginesRegistry$", "-test.count=1", "-test.timeout=5m")
		cmd.Env = append(os.Environ(), ownedTypesChild+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "the database boot failed in its own process:\n%s", out)
		return
	}
	editor := &core.AuthClaims{Roles: []string{"editor"}}
	require.NoError(t, core.AuthorizeContent(context.Background(), everyActionAllowed{}, editor, "notes", core.ActionRead),
		"no engine runs yet")

	_, dsn := testdb.PostgresWithDSN(t)
	admin, api := freeAddr(t), freeAddr(t)
	state := t.TempDir()
	for k, v := range map[string]string{
		"DATABASE_URL":            dsn,
		"DATABASE_REPLICA_URL":    "",
		"APP_ENV":                 "development",
		"ADMIN_LISTEN_ADDR":       admin,
		"API_LISTEN_ADDR":         api,
		"JWT_SECRET":              "owned-types-jwt-secret-0123456789abcdef012345678",
		"ENCRYPTION_KEY":          "owned-types-encryption-key-distinct-01234567890",
		"JWT_KEY_PATH":            filepath.Join(state, "jwt_key.json"),
		"LYEVE_LICENSE_CACHE_DIR": state,
		"LYEVE_LICENSE_KEY":       "",
		"LYEVE_SETUP_TOKEN":       "owned-types-setup-token-0001",
		"LYEVE_MODE":              "",
		"LYEVE_SETUP_MODE":        "",
		"LYEVE_PLUGINS":           "",
		"MIGRATIONS_PATH":         filepath.Join("..", "..", "migrations"),
		"STORAGE_LOCAL_PATH":      t.TempDir(),
	} {
		t.Setenv(k, v)
	}
	bootWithPanicHolder(t)
	awaitStatus(t, "http://"+admin+"/api/admin/setup", http.StatusOK)

	err := core.AuthorizeContent(context.Background(), everyActionAllowed{}, editor, "notes", core.ActionRead)
	require.ErrorIs(t, err, core.ErrNoSchemaEngine)
}
