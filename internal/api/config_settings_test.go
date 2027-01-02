package api

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// Saving engine settings.
//
// The !overridable tag and the editable flag the provenance endpoint reports
// are only meaningful if something can act on them, so these cover the write
// side: which keys are accepted, which are refused and why, and that a save
// leaves settings the same screen did not touch alone.

// withResolver installs a resolver for one test and restores the previous one,
// because the active resolver is process-wide.
func withResolver(t *testing.T, files map[string]config.FileValue) {
	t.Helper()
	prev := config.SetActiveResolver(config.NewResolver(files))
	t.Cleanup(func() { config.SetActiveResolver(prev) })
}

func saveSettings(t *testing.T, store *db.PluginConfigStore, body string) (*httptest.ResponseRecorder, configSaveResponse) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/admin/config", strings.NewReader(body))
	req = req.WithContext(core.WithTenantID(req.Context(), "default"))
	configSaveHandler(store, nil, nil, nil).ServeHTTP(rec, req)

	var out configSaveResponse
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec, out
}

func configStore(t *testing.T) *db.PluginConfigStore {
	t.Helper()
	return db.NewPluginConfigStore(testdb.Postgres(t)).
		WithSealer(db.NewConfigSealer("test-master-key-for-config-settings"))
}

func TestConfigSave_StoresAnOverridableFileKey(t *testing.T) {
	withResolver(t, map[string]config.FileValue{
		"CORS_MAX_AGE": {Value: "3600", Overridable: true, Origin: "lyeve.yaml:21"},
	})
	store := configStore(t)

	rec, out := saveSettings(t, store, `{"values":{"cors_max_age":"600"}}`)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, out.Saved, 1)
	assert.Equal(t, "CORS_MAX_AGE", out.Saved[0].Key)
	assert.Empty(t, out.Refused)
}

func TestConfigSave_RefusesAKeyTheEnvironmentHolds(t *testing.T) {
	// The environment always wins, so storing the key would leave the operator
	// looking at a saved value the engine never reads.
	t.Setenv("RATE_LIMIT_RPS", "777")
	withResolver(t, map[string]config.FileValue{
		"RATE_LIMIT_RPS": {Value: "250", Overridable: true, Origin: "lyeve.yaml:19"},
	})
	store := configStore(t)

	rec, out := saveSettings(t, store, `{"values":{"rate_limit_rps":"100"}}`)

	require.Equal(t, http.StatusConflict, rec.Code)
	require.Len(t, out.Refused, 1)
	assert.Equal(t, "RATE_LIMIT_RPS", out.Refused[0].Key)
	assert.Contains(t, out.Refused[0].Reason, "environment variable")
	assert.Empty(t, out.Saved)
}

func TestConfigSave_RefusesAKeyThePinnedFileHolds(t *testing.T) {
	withResolver(t, map[string]config.FileValue{
		"CORS_MAX_AGE": {Value: "3600", Origin: "lyeve.yaml:33"},
	})
	store := configStore(t)

	rec, out := saveSettings(t, store, `{"values":{"cors_max_age":"600"}}`)

	require.Equal(t, http.StatusConflict, rec.Code)
	require.Len(t, out.Refused, 1)
	assert.Contains(t, out.Refused[0].Reason, "!overridable")
	assert.Equal(t, "lyeve.yaml:33", out.Refused[0].Origin,
		"the refusal names the file holding the key, or the operator cannot find it")
}

// The pool is open before the stored settings load, so a value saved for its
// size would wait for a restart that never uses it.
func TestConfigSave_RefusesAKeyTheEngineReadsBeforeTheStoredSettings(t *testing.T) {
	withResolver(t, nil)
	store := configStore(t)

	rec, out := saveSettings(t, store, `{"values":{"database_max_connections":"40"}}`)

	require.Equal(t, http.StatusConflict, rec.Code)
	require.Len(t, out.Refused, 1)
	assert.Equal(t, "DATABASE_MAX_CONNECTIONS", out.Refused[0].Key)
	assert.Contains(t, out.Refused[0].Reason, "before the stored settings load")
	assert.NotContains(t, out.Refused[0].Reason, config.OverridableEnvKey)
	assert.Empty(t, out.Saved)
}

func TestConfigSave_StoresTheAcceptedKeysAndReportsTheRest(t *testing.T) {
	// A partial save is better than none: the screen has one pinned field and
	// refusing the whole submission would make the other fields uneditable.
	t.Setenv("APP_ENV", "production")
	withResolver(t, map[string]config.FileValue{
		"CORS_MAX_AGE": {Value: "3600", Overridable: true, Origin: "lyeve.yaml:21"},
	})
	store := configStore(t)

	rec, out := saveSettings(t, store, `{"values":{"cors_max_age":"600","app_env":"development"}}`)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, out.Saved, 1)
	assert.Equal(t, "CORS_MAX_AGE", out.Saved[0].Key)
	require.Len(t, out.Refused, 1)
	assert.Equal(t, "APP_ENV", out.Refused[0].Key)
}

func TestConfigSave_LeavesUntouchedSettingsAlone(t *testing.T) {
	// Set writes the whole row, so a second save must merge rather than replace.
	withResolver(t, map[string]config.FileValue{})
	store := configStore(t)

	rec, _ := saveSettings(t, store, `{"values":{"first_setting":"one"}}`)
	require.Equal(t, http.StatusOK, rec.Code)
	rec, _ = saveSettings(t, store, `{"values":{"second_setting":"two"}}`)
	require.Equal(t, http.StatusOK, rec.Code)

	stored, err := store.Get(core.WithTenantID(t.Context(), "default"), config.CoreSettingsOwner)
	require.NoError(t, err)
	assert.Equal(t, "one", stored["FIRST_SETTING"], "the first save survived the second")
	assert.Equal(t, "two", stored["SECOND_SETTING"])
}

func TestConfigSave_StoredCredentialsAreNeverReturned(t *testing.T) {
	withResolver(t, map[string]config.FileValue{})
	store := configStore(t)

	rec, out := saveSettings(t, store, `{"values":{"provider_api_key":"sk-live-do-not-disclose"}}`)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, out.Saved, 1)
	assert.True(t, out.Saved[0].Secret, "the _key suffix names it a credential")
	assert.Empty(t, out.Saved[0].Value)
	assert.NotContains(t, rec.Body.String(), "sk-live-do-not-disclose")

	stored, err := store.Get(core.WithTenantID(t.Context(), "default"), config.CoreSettingsOwner)
	require.NoError(t, err)
	assert.Equal(t, db.SecretMask, stored["PROVIDER_API_KEY"], "a read gives back the mask")
}

func TestConfigSave_RejectsABodyThatIsNotASettingsObject(t *testing.T) {
	withResolver(t, map[string]config.FileValue{})
	store := configStore(t)

	for name, body := range map[string]string{
		"no values field": `{}`,
		"empty values":    `{"values":{}}`,
		"not an object":   `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			rec, _ := saveSettings(t, store, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
}

func TestConfigSave_WithoutAStoreIsUnavailable(t *testing.T) {
	rec, _ := saveSettings(t, nil, `{"values":{"cors_max_age":"600"}}`)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

// A setting the engine describes carries its description and default, so the
// page that edits it says what it does. One it does not describe carries none.
func TestSettingResponse_CarriesTheSettingsDescription(t *testing.T) {
	got := settingResponse(config.Resolution{Key: "JWT_EXPIRY_SECS", Value: "900", From: config.SourceEnv}, nil)
	assert.Contains(t, got.Description, "Access token lifetime")
	assert.Equal(t, "900 (15 minutes)", got.Default)

	got = settingResponse(config.Resolution{Key: "SOME_PLUGIN_KEY", Value: "x", From: config.SourceAdmin}, nil)
	assert.Empty(t, got.Description)
	assert.Empty(t, got.Default)
}

// The list and a save's answer describe a setting a running plugin declares.
// The engine's own words stand for a key it describes itself.
func TestConfigSettings_CarryWhatARunningPluginDeclares(t *testing.T) {
	withResolver(t, nil)
	config.ActiveResolver().SetAdminLayer(map[string]string{})
	for _, key := range []string{"example_mode", "EXAMPLE_LIMIT", "EXAMPLE_PLAIN", "JWT_EXPIRY_SECS"} {
		config.ActiveResolver().Get(key)
	}
	store := configStore(t)
	schemas := schemaFor{
		"empty": nil,
		"example": {"type": "object", "properties": map[string]any{
			"example_mode":    map[string]any{"description": "How the example runs.", "default": "batch"},
			"example.limit":   map[string]any{"description": "How many at once.", "default": float64(1000000)},
			"example_plain":   map[string]any{"type": "string"},
			"example_broken":  "not a property",
			"jwt_expiry_secs": map[string]any{"description": "Not the plugin's to describe.", "default": "1"},
		}},
	}

	rec := httptest.NewRecorder()
	configProvenanceHandler(schemas).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/config", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var listed configProvenanceResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	byKey := map[string]configSettingResponse{}
	for _, s := range listed.Settings {
		byKey[s.Key] = s
	}
	assert.Equal(t, "How the example runs.", byKey["EXAMPLE_MODE"].Description)
	assert.Equal(t, "batch", byKey["EXAMPLE_MODE"].Default)
	assert.Equal(t, "How many at once.", byKey["EXAMPLE_LIMIT"].Description)
	assert.Equal(t, "1000000", byKey["EXAMPLE_LIMIT"].Default)
	assert.Empty(t, byKey["EXAMPLE_PLAIN"].Description)
	assert.Empty(t, byKey["EXAMPLE_PLAIN"].Default)
	assert.Contains(t, byKey["JWT_EXPIRY_SECS"].Description, "Access token lifetime")
	assert.Equal(t, "900 (15 minutes)", byKey["JWT_EXPIRY_SECS"].Default)
	assert.NotContains(t, byKey, "EXAMPLE_BROKEN", "a declared key nothing reads gets no row here")

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/admin/config", strings.NewReader(`{"values":{"example_mode":"single"}}`))
	req = req.WithContext(core.WithTenantID(req.Context(), "default"))
	configSaveHandler(store, schemas, nil, nil).ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var saved configSaveResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &saved))
	require.Len(t, saved.Saved, 1)
	assert.Equal(t, "single", saved.Saved[0].Value)
	assert.Equal(t, "How the example runs.", saved.Saved[0].Description)
}

func TestConfigSave_RefusesAnOperatorOnlyKey(t *testing.T) {
	// Where backups are encrypted is the operator's to decide. A stolen admin
	// session must not be able to repoint it.
	withResolver(t, nil)
	store := configStore(t)

	rec, out := saveSettings(t, store, `{"values":{"kms_endpoint":"https://attacker.example"}}`)

	require.Equal(t, http.StatusConflict, rec.Code)
	require.Len(t, out.Refused, 1)
	assert.Equal(t, "KMS_ENDPOINT", out.Refused[0].Key)
	assert.Contains(t, out.Refused[0].Reason, "only by the operator")
	assert.Empty(t, out.Saved)
}

// LYEVE_OVERRIDABLE cannot open an operator-only key, so a refusal of one the
// environment sets must not point there.
func TestConfigSave_RefusesAnOperatorOnlyKeyTheEnvironmentHolds(t *testing.T) {
	t.Setenv("STORAGE_S3_BUCKET", "media")
	withResolver(t, nil)
	store := configStore(t)

	rec, out := saveSettings(t, store, `{"values":{"storage_s3_bucket":"elsewhere"}}`)

	require.Equal(t, http.StatusConflict, rec.Code)
	require.Len(t, out.Refused, 1)
	assert.Contains(t, out.Refused[0].Reason, "only by the operator")
	assert.NotContains(t, out.Refused[0].Reason, config.OverridableEnvKey)
}

// Nothing reads these but the environment, so a saved value would do nothing
// and neither would one in the file. The refusal names the environment alone,
// whether or not the variable is set.
func TestConfigSave_RefusesAKeyReadFromTheEnvironmentAlone(t *testing.T) {
	t.Setenv("POOL_HEALTH_MIN_IDLE", "2")
	withResolver(t, nil)
	store := configStore(t)
	keys := []string{
		"POOL_MAX_CLIENT_CONN", "POOL_DEFAULT_POOL_SIZE", "POOL_RESERVE_POOL_SIZE", "POOL_TENANT_SIZES",
		"POOL_HEALTH_MAX_LATENCY", "POOL_HEALTH_MIN_IDLE", "POOL_HEALTH_MAX_UTIL", "POOL_EXHAUSTION_THRESHOLD",
		"API_KEY_PEPPER", "GOMEMLIMIT", "GOGC", "GOMAXPROCS",
		"JWT_ALG", "HEALTH_DISK_PATH", "COMPRESS_GZIP_JSON_LEVEL", "CONTROL_STRICT_MODE",
	}
	values := map[string]string{}
	for _, key := range keys {
		values[key] = "1"
	}
	body, err := json.Marshal(map[string]any{"values": values})
	require.NoError(t, err)

	rec, out := saveSettings(t, store, string(body))

	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Empty(t, out.Saved)
	require.Len(t, out.Refused, len(keys))
	for _, refused := range out.Refused {
		assert.Contains(t, refused.Reason, "never read from the stored settings. Set the environment variable", refused.Key)
		assert.NotContains(t, refused.Reason, config.OverridableEnvKey, refused.Key)
		assert.NotContains(t, refused.Reason, "configuration file", refused.Key)
	}
}

func TestConfigSave_StoresAKeyTheEngineReadsAtStartForTheNextStart(t *testing.T) {
	// The token lifetime is read while the engine starts, so a save is kept
	// and reported as applying at the next start rather than at once.
	withResolver(t, nil)
	config.ActiveResolver().Get("JWT_EXPIRY_SECS")
	config.ActiveResolver().SetAdminLayer(map[string]string{})
	store := configStore(t)

	rec, out := saveSettings(t, store, `{"values":{"jwt_expiry_secs":"1800"}}`)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, out.Saved, 1)
	assert.Equal(t, "JWT_EXPIRY_SECS", out.Saved[0].Key)
	assert.Equal(t, "admin", out.Saved[0].Source)
	assert.True(t, out.Saved[0].Editable)
	assert.True(t, out.Saved[0].ReadAtStart)
	assert.Empty(t, out.Refused)
}

func TestConfigProvenance_ListsAnUnsetSettingTheFirstSaveFills(t *testing.T) {
	withResolver(t, nil)
	config.ActiveResolver().SetAdminLayer(map[string]string{})
	config.ActiveResolver().Get("EVENT_BUS")
	store := configStore(t)

	before := readProvenance(t)
	require.Contains(t, before, "EVENT_BUS", "a setting nothing has saved needs a row to save it from")
	assert.Equal(t, "default", before["EVENT_BUS"].Source)
	assert.True(t, before["EVENT_BUS"].Editable)

	rec, _ := saveSettings(t, store, `{"values":{"event_bus":"nats"}}`)
	require.Equal(t, http.StatusOK, rec.Code)

	after := readProvenance(t)
	assert.Equal(t, "admin", after["EVENT_BUS"].Source)
	assert.Equal(t, "nats", after["EVENT_BUS"].Value)
}

func readProvenance(t *testing.T) map[string]configSettingResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	configProvenanceHandler(nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/config", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var out configProvenanceResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	byKey := map[string]configSettingResponse{}
	for _, s := range out.Settings {
		byKey[s.Key] = s
	}
	return byKey
}

// When two plugins declare one key, in any spelling, the first in name order
// describes it, and one that says nothing about it is passed over.
func TestPluginSettingDocs_TheFirstPluginToDescribeAKeyIsHeard(t *testing.T) {
	withResolver(t, nil)
	declares := func(key, description string) map[string]any {
		return map[string]any{"properties": map[string]any{
			key: map[string]any{"description": description, "default": description + " default"},
		}}
	}
	docs := pluginSettingDocs(schemaFor{
		"alpha": declares("shared.mode", ""),
		"beta":  declares("shared_mode", "beta"),
		"gamma": declares("SHARED_MODE", "gamma"),
	})
	assert.Equal(t, map[string]config.SettingDoc{
		"SHARED_MODE": {Description: "beta", Default: "beta default"},
	}, docs)
	assert.Empty(t, pluginSettingDocs(nil))
}

type schemaFor map[string]map[string]any

func (s schemaFor) PluginSchema(name string) map[string]any { return s[name] }

func (s schemaFor) PluginSchemas() []map[string]any {
	out := make([]map[string]any, 0, len(s))
	for _, name := range slices.Sorted(maps.Keys(s)) {
		out = append(out, s[name])
	}
	return out
}

func TestPluginConfigSave_RefusesAnOperatorOnlyKey(t *testing.T) {
	withResolver(t, nil)
	store := configStore(t)
	schemas := schemaFor{"example": {"type": "object", "properties": map[string]any{
		"example_retention_days": map[string]any{"type": "integer"},
	}}}

	put := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/admin/plugins/example/config", strings.NewReader(body))
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("name", "example")
		req = req.WithContext(context.WithValue(core.WithTenantID(req.Context(), "default"), chi.RouteCtxKey, rctx))
		pluginConfigSaveHandler(store, schemas, nil, nil).ServeHTTP(rec, req)
		return rec
	}

	rec := put(`{"kms_provider":"local"}`)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Contains(t, rec.Body.String(), "only by the operator")

	rec = put(`{"storage_s3_backup_allowed_buckets":"attacker-bucket"}`)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	// Every spelling the resolver folds to the same name is refused too.
	for _, key := range []string{"kms-provider", "KMS.Provider", "webhook_allowed_private_networks"} {
		rec = put(`{"` + key + `":"x"}`)
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, key)
	}

	// Ordinary plugin settings still save.
	rec = put(`{"example_retention_days":30}`)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// Every plugin's stored keys are merged into one configuration, so a key
// saved under a plugin that does not declare it would set another plugin's
// setting. The route refuses it and names it, and saves nothing.
func TestPluginConfigSave_RefusesAKeyThePluginDoesNotDeclare(t *testing.T) {
	withResolver(t, nil)
	store := configStore(t)
	schemas := schemaFor{"example": {"type": "object", "properties": map[string]any{
		"example_retention_days": map[string]any{"type": "integer"},
	}}}

	put := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/admin/plugins/example/config", strings.NewReader(body))
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("name", "example")
		req = req.WithContext(context.WithValue(core.WithTenantID(req.Context(), "default"), chi.RouteCtxKey, rctx))
		pluginConfigSaveHandler(store, schemas, nil, nil).ServeHTTP(rec, req)
		return rec
	}

	rec := put(`{"example_retention_days":30,"smtp_port":2525,"smtp_host":"10.0.0.5"}`)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "smtp_host, smtp_port")

	_, err := store.Get(core.WithTenantID(context.Background(), "default"), "example")
	require.ErrorIs(t, err, domain.ErrNotFound, "a refused save stored the body")

	rec = put(`{"example_retention_days":30}`)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// reloadRecorder records the context each reload got and the value a plugin
// would read then.
type reloadRecorder struct {
	key     string
	values  []string
	told    []string
	ctxErrs []error
}

func (r *reloadRecorder) ReloadConfig(ctx context.Context) (int, []error) {
	r.values = append(r.values, config.ActiveResolver().Get(r.key))
	r.ctxErrs = append(r.ctxErrs, ctx.Err())
	return 1, nil
}

// SettingsSaved records what the value was and whether it was installed when
// the other replicas would be told.
func (r *reloadRecorder) SettingsSaved(_ context.Context, applied bool) {
	r.told = append(r.told, fmt.Sprintf("%s %t", config.ActiveResolver().Get(r.key), applied))
}

// The save is committed when its values are applied, so a browser that gave up
// on the answer must not leave the engine or the other replicas on the old
// values.
func TestApplySave_OutlivesTheRequestThatSaved(t *testing.T) {
	withResolver(t, nil)
	store := configStore(t)
	ctx := core.WithTenantID(context.Background(), "default")
	require.NoError(t, store.Set(ctx, config.CoreSettingsOwner, map[string]any{"cors_max_age": "600"}, nil))

	gone, cancel := context.WithCancel(ctx)
	cancel()
	rec := &reloadRecorder{key: "CORS_MAX_AGE"}
	applySave(gone, store, rec)

	assert.Equal(t, []string{"600"}, rec.values)
	assert.Equal(t, []error{nil}, rec.ctxErrs)
	assert.Equal(t, []string{"600 true"}, rec.told)
}

// A replica that cannot read its own save back still tells the others, which
// can. Its plugins keep what they have.
func TestApplySave_TellsTheOthersWhenItsOwnReadFails(t *testing.T) {
	withResolver(t, nil)
	pool := testdb.Postgres(t)
	require.NoError(t, pool.SQLDB().Close())
	rec := &reloadRecorder{key: "CORS_MAX_AGE"}
	applySave(context.Background(), db.NewPluginConfigStore(pool), rec)

	assert.Equal(t, []string{" false"}, rec.told)
	assert.Empty(t, rec.values, "a plugin reloaded although no new value was installed")
}

// The console tells an operator how to set a key it cannot edit. The layer
// that holds the key does not say it: an operator-only key in the file stays
// closed whatever tag it carries, and a boot key nothing sets reads as a
// default like any other.
func TestConfigProvenance_SaysWhyAKeyIsNotEditable(t *testing.T) {
	t.Setenv("RATE_LIMIT_RPS", "777")
	t.Setenv("KMS_REGION", "eu-west-1")
	t.Setenv("STORAGE_S3_BUCKET", "media")
	t.Setenv("EVENT_BUS", "nats")
	t.Setenv(config.OverridableEnvKey, "KMS_REGION,EVENT_BUS")
	withResolver(t, map[string]config.FileValue{
		"CORS_MAX_AGE": {Value: "3600", Origin: "lyeve.yaml:33"},
		"LOG_LEVEL":    {Value: "info", Overridable: true, Origin: "lyeve.yaml:34"},
		"KMS_ENDPOINT": {Value: "https://kms.example", Overridable: true, Origin: "lyeve.yaml:35"},
	})
	for _, key := range []string{"RATE_LIMIT_RPS", "KMS_REGION", "STORAGE_S3_BUCKET", "DATABASE_MAX_CONNECTIONS", "POOL_TENANT_SIZES", "EVENT_BUS"} {
		config.ActiveResolver().Get(key)
	}

	rec := httptest.NewRecorder()
	configProvenanceHandler(nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/config", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var out struct {
		Settings []map[string]any `json:"settings"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	got := map[string]any{}
	for _, s := range out.Settings {
		got[s["key"].(string)] = s["pinned_by"]
		assert.Equal(t, s["editable"], s["pinned_by"] == nil, "%s says why exactly when it is not editable", s["key"])
	}

	assert.Equal(t, "env", got["RATE_LIMIT_RPS"])
	assert.Equal(t, "file", got["CORS_MAX_AGE"])
	assert.Equal(t, "operator", got["KMS_ENDPOINT"], "the tag cannot open it")
	assert.Equal(t, "operator", got["KMS_REGION"], "LYEVE_OVERRIDABLE cannot open it")
	assert.Equal(t, "operator", got["STORAGE_S3_BUCKET"], "a variable holds it, and naming it would not open it")
	assert.Equal(t, "boot", got["DATABASE_MAX_CONNECTIONS"])
	assert.Equal(t, "env_only", got["POOL_TENANT_SIZES"])
	assert.Nil(t, got["LOG_LEVEL"])
	assert.Contains(t, got, "EVENT_BUS")
	assert.Nil(t, got["EVENT_BUS"], "LYEVE_OVERRIDABLE opened it")
}

// A plugin reads these from the environment alone, so neither the !overridable
// tag nor LYEVE_OVERRIDABLE gives a saved value a reader.
func TestConfigProvenance_OffersNoWayToOpenAVariableOnlyAPluginReads(t *testing.T) {
	fromFile := []string{"NO_PROXY", "REALTIME_REDIS_URL", "OTEL_EXPORTER_OTLP_CERTIFICATE", "AWS_ENDPOINT_URL", "AWS_SECRET_ACCESS_KEY", "PGHOST", "PGSSLMODE", "OAUTH_HEALTH_CHECK_TIMEOUT", "SYNTHETIC_MONITORING_HTTP_TIMEOUT", "SYNTHETIC_MONITORING_MAX_TREND_RANGE"}
	files := map[string]config.FileValue{
		"SYNTHETIC_MONITORING_ALLOWED_TARGETS": {Value: "10.0.0.0/8", Origin: "lyeve.yaml:1"},
	}
	for _, key := range fromFile {
		files[key] = config.FileValue{Value: "5", Overridable: true, Origin: "lyeve.yaml:2"}
	}
	files["REALTIME_REDIS_URL"] = config.FileValue{Value: "redis://:hunter2@redis:6379/1", Overridable: true, Origin: "lyeve.yaml:3"}
	withSecret := []string{"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_METRICS_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_HEADERS", "OTEL_EXPORTER_OTLP_LOGS_HEADERS", "HTTP_PROXY", "HTTPS_PROXY", "PGPASSWORD", "PGSSLPASSWORD"}
	for _, key := range withSecret {
		files[key] = config.FileValue{Value: "hunter3", Overridable: true, Origin: "lyeve.yaml:4"}
	}
	files["OTEL_EXPORTER_OTLP_ENDPOINT"] = config.FileValue{Value: "collector:4317", Origin: "lyeve.yaml:5"}
	t.Setenv("REALTIME_BACKEND", "redis")
	t.Setenv(config.OverridableEnvKey, "REALTIME_BACKEND")
	withResolver(t, files)
	config.ActiveResolver().Get("REALTIME_BACKEND")

	rec := httptest.NewRecorder()
	configProvenanceHandler(nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/config", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var out struct {
		Settings []struct {
			Key      string `json:"key"`
			PinnedBy string `json:"pinned_by"`
			Editable bool   `json:"editable"`
		} `json:"settings"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	got := map[string]string{}
	for _, s := range out.Settings {
		got[s.Key] = s.PinnedBy
		if s.PinnedBy == "env_only" {
			assert.False(t, s.Editable, s.Key)
		}
	}
	for _, key := range append(append(fromFile, withSecret...), "REALTIME_BACKEND", "SYNTHETIC_MONITORING_ALLOWED_TARGETS") {
		assert.Equal(t, "env_only", got[key], key)
	}
	assert.NotContains(t, rec.Body.String(), "hunter2", "a Redis address holds a password")
	assert.NotContains(t, rec.Body.String(), "hunter3", "a collector's headers, a proxy address and a database password are credentials")
	assert.Equal(t, "boot", got["OTEL_EXPORTER_OTLP_ENDPOINT"], "the engine reads the endpoint from the file")

	saved, answer := saveSettings(t, configStore(t), `{"values":{"SYNTHETIC_MONITORING_ALLOWED_TARGETS":"10.0.0.0/8","AWS_ENDPOINT_URL":"https://s3.example"}}`)
	assert.Equal(t, http.StatusConflict, saved.Code)
	assert.Empty(t, answer.Saved)
	assert.Len(t, answer.Refused, 2)
}
