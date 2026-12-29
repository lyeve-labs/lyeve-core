package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// configWriteRig sends config writes as a super admin from a known address,
// with every audit entry kept.
type configWriteRig struct {
	t     *testing.T
	audit *recordingAuditWriter
	admin uuid.UUID
}

func newConfigWriteRig(t *testing.T) *configWriteRig {
	audit := &recordingAuditWriter{}
	compliance.RegisterAuditWriter(audit)
	t.Cleanup(compliance.ClearAuditWriter)
	return &configWriteRig{t: t, audit: audit, admin: uuid.New()}
}

func (g *configWriteRig) send(h http.HandlerFunc, method, path, body, plugin string) *httptest.ResponseRecorder {
	g.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = "198.51.100.9:4100"
	ctx := core.WithTenantID(req.Context(), "default")
	ctx = context.WithValue(ctx, core.ClaimsKey, &core.AuthClaims{UserID: g.admin.String(), Roles: []string{"super_admin"}})
	if plugin != "" {
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("name", plugin)
		ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req.WithContext(ctx))
	require.Equal(g.t, http.StatusOK, rec.Code, rec.Body.String())
	return rec
}

// last returns the newest entry for action, failing when there is none.
func (g *configWriteRig) last(action string) compliance.AuditEntry {
	g.t.Helper()
	e, ok := g.audit.actions()[action]
	require.True(g.t, ok, "no %s entry", action)
	assert.Equal(g.t, "default", e.TenantID, action)
	assert.Equal(g.t, "198.51.100.9", e.IP, action)
	require.IsType(g.t, &uuid.UUID{}, e.UserID, action)
	assert.Equal(g.t, g.admin, *e.UserID.(*uuid.UUID), action)
	return e
}

// An install settings save is recorded with the stored settings before and
// after it, and a credential in either is the mask.
func TestConfigSave_IsAuditedWithCredentialsMasked(t *testing.T) {
	withResolver(t, map[string]config.FileValue{})
	store := configStore(t)
	g := newConfigWriteRig(t)
	save := configSaveHandler(store, nil, nil, auditOnlyHost{})

	g.send(save, http.MethodPut, "/api/admin/config", `{"values":{"provider_api_key":"sk-live-do-not-disclose"}}`, "")
	e := g.last("config.update")
	assert.Equal(t, "plugin_config", e.ResourceType)
	assert.Equal(t, config.CoreSettingsOwner, e.ResourceID)
	assert.JSONEq(t, `{}`, e.BeforeJSON)
	assert.JSONEq(t, `{"PROVIDER_API_KEY":"`+db.SecretMask+`"}`, e.AfterJSON)

	g.send(save, http.MethodPut, "/api/admin/config", `{"values":{"JWT_EXPIRY_SECS":"600"}}`, "")
	e = g.last("config.update")
	assert.JSONEq(t, `{"PROVIDER_API_KEY":"`+db.SecretMask+`"}`, e.BeforeJSON)
	assert.JSONEq(t, `{"PROVIDER_API_KEY":"`+db.SecretMask+`","JWT_EXPIRY_SECS":"600"}`, e.AfterJSON)
	for _, entry := range g.audit.entries {
		assert.NotContains(t, entry.BeforeJSON+entry.AfterJSON, "sk-live-do-not-disclose")
	}
}

// A plugin's configuration save and reset are each recorded with the stored
// configuration before and after, and a credential in either is the mask.
func TestPluginConfigSaveAndReset_AreAuditedWithCredentialsMasked(t *testing.T) {
	withResolver(t, nil)
	store := configStore(t)
	g := newConfigWriteRig(t)
	schemas := schemaFor{"example": {"type": "object", "properties": map[string]any{
		"example_retention_days": map[string]any{"type": "integer"},
		"example_api_key":        map[string]any{"type": "string"},
	}}}
	save := pluginConfigSaveHandler(store, schemas, nil, auditOnlyHost{})
	reset := pluginConfigResetHandler(store, schemas, nil, auditOnlyHost{})
	const path = "/api/admin/plugins/example/config"

	g.send(save, http.MethodPut, path, `{"example_retention_days":30,"example_api_key":"sk-plugin-do-not-disclose"}`, "example")
	e := g.last("plugin.config.update")
	assert.Equal(t, "plugin_config", e.ResourceType)
	assert.Equal(t, "example", e.ResourceID)
	assert.Empty(t, e.BeforeJSON, "nothing was stored before the first save")
	assert.JSONEq(t, `{"example_retention_days":30,"example_api_key":"`+db.SecretMask+`"}`, e.AfterJSON)

	g.send(save, http.MethodPut, path, `{"example_retention_days":45,"example_api_key":"`+db.SecretMask+`"}`, "example")
	e = g.last("plugin.config.update")
	assert.JSONEq(t, `{"example_retention_days":30,"example_api_key":"`+db.SecretMask+`"}`, e.BeforeJSON)
	assert.JSONEq(t, `{"example_retention_days":45,"example_api_key":"`+db.SecretMask+`"}`, e.AfterJSON)

	g.send(reset, http.MethodPost, path+"/reset", "", "example")
	e = g.last("plugin.config.reset")
	assert.Equal(t, "example", e.ResourceID)
	assert.JSONEq(t, `{"example_retention_days":45,"example_api_key":"`+db.SecretMask+`"}`, e.BeforeJSON)
	assert.Empty(t, e.AfterJSON, "a reset leaves nothing stored")

	for _, entry := range g.audit.entries {
		assert.NotContains(t, entry.BeforeJSON+entry.AfterJSON, "sk-plugin-do-not-disclose")
	}
}

// A plugin may name its credential with the bare word, as an SMTP password is
// named password. Its audit entries carry the mask for that key too, in any
// case, on the first save and on a save that sends the mask back.
func TestPluginConfigSave_AuditMasksABareCredentialName(t *testing.T) {
	for _, key := range []string{"password", "secret", "token", "api_key", "PASSWORD", "Token"} {
		t.Run(key, func(t *testing.T) {
			withResolver(t, nil)
			store := configStore(t)
			g := newConfigWriteRig(t)
			schemas := schemaFor{"email": {"type": "object", "properties": map[string]any{
				"host":     map[string]any{"type": "string"},
				"port":     map[string]any{"type": "string"},
				"username": map[string]any{"type": "string"},
				key:        map[string]any{"type": "string"},
			}}}
			save := pluginConfigSaveHandler(store, schemas, nil, auditOnlyHost{})
			const path = "/api/admin/plugins/email/config"

			g.send(save, http.MethodPut, path, `{"host":"localhost","port":"1025","username":"rt","`+key+`":"smtp-do-not-disclose"}`, "email")
			e := g.last("plugin.config.update")
			assert.JSONEq(t, `{"host":"localhost","port":"1025","username":"rt","`+key+`":"`+db.SecretMask+`"}`, e.AfterJSON)

			g.send(save, http.MethodPut, path, `{"host":"localhost","port":"1026","username":"rt","`+key+`":"`+db.SecretMask+`"}`, "email")
			e = g.last("plugin.config.update")
			assert.JSONEq(t, `{"host":"localhost","port":"1025","username":"rt","`+key+`":"`+db.SecretMask+`"}`, e.BeforeJSON)

			for _, entry := range g.audit.entries {
				assert.NotContains(t, entry.BeforeJSON+entry.AfterJSON, "smtp-do-not-disclose")
			}
		})
	}
}
