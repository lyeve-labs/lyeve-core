package config

import (
	"context"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
)

type rowsStore []db.PluginConfigRow

func (s rowsStore) ListAll(context.Context) ([]db.PluginConfigRow, error) { return s, nil }

func storeSettings(t *testing.T, values map[string]any) {
	t.Helper()
	_, err := RefreshAdminLayer(context.Background(), rowsStore{{PluginName: CoreSettingsOwner, Config: values}})
	require.NoError(t, err)
}

// Load reads the token lifetime before the stored layer is installed. A value
// saved for it stays editable and is reported as waiting for the next start.
func TestResolver_KeyReadOnlyAtStartIsFlaggedAndStaysEditable(t *testing.T) {
	r := NewResolver(nil)
	prev := SetActiveResolver(r)
	t.Cleanup(func() { SetActiveResolver(prev) })

	r.Get("JWT_EXPIRY_SECS")
	storeSettings(t, map[string]any{"JWT_EXPIRY_SECS": "1800"})

	res := r.Resolve("JWT_EXPIRY_SECS")
	assert.True(t, res.Overridable)
	assert.True(t, res.ReadAtStart)
	assert.Equal(t, SourceAdmin, res.From)
	assert.Equal(t, "1800", res.Value)
}

func TestResolver_KeyReadAgainAfterTheStoredLayerIsNotFlagged(t *testing.T) {
	r := NewResolver(nil)
	prev := SetActiveResolver(r)
	t.Cleanup(func() { SetActiveResolver(prev) })

	r.Get("EXAMPLE_HOST")
	storeSettings(t, map[string]any{"EXAMPLE_HOST": "mail.example"})

	assert.Equal(t, "mail.example", r.Get("EXAMPLE_HOST"))
	assert.False(t, r.Resolve("EXAMPLE_HOST").ReadAtStart)
}

// bootConfig loads the engine's settings from the environment alone, the way
// boot does before the database is open.
func bootConfig(t *testing.T) *Config {
	t.Helper()
	for k, v := range map[string]string{
		"APP_ENV":        "development",
		"DATABASE_URL":   "postgres://boot@localhost/boot",
		"JWT_SECRET":     "stored-settings-jwt-secret-0123456789abcdef",
		"ENCRYPTION_KEY": "stored-settings-encryption-key-0123456789ab",
		"LYEVE_CONFIG":   t.TempDir(),
	} {
		t.Setenv(k, v)
	}
	prev := ActiveResolver()
	t.Cleanup(func() { SetActiveResolver(prev) })
	cfg, err := Load()
	require.NoError(t, err)
	return cfg
}

func TestApplyStoredSettings_StoredValueTakesEffectAtStart(t *testing.T) {
	cfg := bootConfig(t)
	require.Equal(t, int64(defaultJWTExpirySecs), cfg.JWTExpirySecs)

	storeSettings(t, map[string]any{
		"JWT_EXPIRY_SECS":          "1800",
		"DATABASE_MAX_CONNECTIONS": "3",
	})
	changed, err := ApplyStoredSettings(cfg)
	require.NoError(t, err)

	assert.Equal(t, int64(1800), cfg.JWTExpirySecs)
	assert.Equal(t, int32(defaultMaxConns), cfg.DatabaseMaxConns, "the pool was opened before the stored layer, so its size keeps the boot value")
	assert.Equal(t, []string{"JWTExpirySecs"}, changed)
	assert.True(t, ActiveResolver().Resolve("JWT_EXPIRY_SECS").ReadAtStart,
		"the second read is part of starting, so a later save still waits for the next start")
}

func TestApplyStoredSettings_EnvironmentStillWins(t *testing.T) {
	t.Setenv("JWT_EXPIRY_SECS", "600")
	cfg := bootConfig(t)

	storeSettings(t, map[string]any{"JWT_EXPIRY_SECS": "1800"})
	changed, err := ApplyStoredSettings(cfg)
	require.NoError(t, err)

	assert.Equal(t, int64(600), cfg.JWTExpirySecs)
	assert.Empty(t, changed)
}

func TestApplyStoredSettings_InvalidStoredValueKeepsTheBootValues(t *testing.T) {
	cfg := bootConfig(t)

	storeSettings(t, map[string]any{"JWT_EXPIRY_SECS": "a week"})
	changed, err := ApplyStoredSettings(cfg)
	require.Error(t, err)

	assert.Equal(t, int64(defaultJWTExpirySecs), cfg.JWTExpirySecs)
	assert.Empty(t, changed)
}

// The engine is already running on these when the stored layer loads, so none
// of them may be offered for a save that no start would use.
func TestProvenance_NoSettingReadBeforeTheStoredLayerIsEditable(t *testing.T) {
	bootConfig(t)
	stored := map[string]any{}
	for key := range bootKeys {
		stored[key] = "stored"
	}
	storeSettings(t, stored)

	read := ActiveResolver().ReadKeys()
	for key := range bootKeys {
		assert.Contains(t, read, key, "the engine reads no such key")
		res := ActiveResolver().Resolve(key)
		assert.False(t, res.Overridable, "%s is offered as editable", key)
		assert.NotEqual(t, SourceAdmin, res.From, "%s reports a stored value the engine does not run on", key)
	}
	assert.Subset(t, ActiveResolver().IgnoredAdminKeys(), []string{"DATABASE_MAX_CONNECTIONS", "STORAGE_DRIVER"},
		"boot names the stored values it ignores")
}

func TestBootFields_NameTheConfigTheyKeep(t *testing.T) {
	cfg := reflect.TypeOf(Config{})
	for name := range bootFields {
		_, ok := cfg.FieldByName(name)
		assert.True(t, ok, "Config has no field %s", name)
	}
}

// Opening a key hands it to the runtime settings of a running engine. A key
// read before the stored layer stays closed to that layer all the same.
func TestResolver_OpeningABootKeyDoesNotOfferItForASave(t *testing.T) {
	t.Setenv("CPU_QUOTA", "2")
	t.Setenv("CORS_MAX_AGE", "60")
	t.Setenv(OverridableEnvKey, "CPU_QUOTA,CORS_MAX_AGE")
	r := NewResolver(map[string]FileValue{
		"MEMORY_LIMIT_BYTES":       {Value: "1024", Overridable: true, Origin: "lyeve.yaml:3"},
		"DATABASE_MAX_CONNECTIONS": {Value: "9", Origin: "lyeve.yaml:4"},
	})
	r.SetAdminLayer(map[string]string{"CPU_QUOTA": "8", "MEMORY_LIMIT_BYTES": "2048", "DATABASE_MAX_CONNECTIONS": "3"})

	cpu := r.Resolve("CPU_QUOTA")
	assert.Equal(t, "2", cpu.Value)
	assert.Equal(t, SourceEnv, cpu.From)
	assert.True(t, cpu.Opened)
	assert.False(t, cpu.Overridable)

	memory := r.Resolve("MEMORY_LIMIT_BYTES")
	assert.Equal(t, "1024", memory.Value)
	assert.Equal(t, "lyeve.yaml:3", memory.Origin)
	assert.True(t, memory.Opened)
	assert.False(t, memory.Overridable)

	assert.False(t, r.Resolve("DATABASE_MAX_CONNECTIONS").Opened)

	cors := r.Resolve("CORS_MAX_AGE")
	assert.True(t, cors.Opened)
	assert.True(t, cors.Overridable)
}

// A setting read from the environment alone has no second reader, so the
// stored layer never answers for it and boot names a value stored earlier.
func TestResolver_EnvironmentOnlyKeyIgnoresTheAdminLayer(t *testing.T) {
	stored := map[string]string{"AWS_ENDPOINT_URL": "stored", "AWS_SECRET_ACCESS_KEY": "stored", "OTEL_EXPORTER_OTLP_HEADERS": "stored", "PGSSLMODE": "stored"}
	for key := range envOnlyKeys {
		stored[key] = "stored"
	}
	r := NewResolver(nil)
	r.SetAdminLayer(stored)
	for key := range stored {
		res := r.Resolve(key)
		assert.True(t, res.EnvOnly, key)
		assert.False(t, res.Overridable, "%s is offered as editable", key)
		assert.Empty(t, res.Value, "%s reports a stored value the engine does not run on", key)
	}
	assert.Len(t, r.IgnoredAdminKeys(), len(stored))
	assert.False(t, r.Resolve("PGVECTOR_LISTS").EnvOnly, "the Postgres driver reads no name with an underscore")

	t.Setenv(OverridableEnvKey, "POOL_MAX_CLIENT_CONN")
	t.Setenv("POOL_MAX_CLIENT_CONN", "50")
	r = NewResolver(nil)
	r.SetAdminLayer(stored)
	res := r.Resolve("pool.max-client-conn")
	assert.Equal(t, "50", res.Value)
	assert.Equal(t, SourceEnv, res.From)
	assert.False(t, res.Overridable, "opening a key does not give it a second reader")
}
