package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/jsonpool"
	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
	"github.com/lyeve-labs/lyeve-core/pkg/reqparse"
)

// Plugin configuration.
//
// Stored configuration fills keys the environment and the configuration file do
// not set, and a file key may open itself to this layer with the !overridable
// tag. A save installs the new values on the running engine, so a plugin that
// reads its configuration per request picks them up without a restart. One that
// cached it at Start sees the change when it reloads.
//
// Credentials are encrypted at rest and never returned: a set credential reads
// as db.SecretMask, and submitting the mask back leaves the stored value alone.

// pluginConfigHandler serves a plugin's stored configuration.
// GET /api/admin/plugins/{name}/config
func pluginConfigHandler(store *db.PluginConfigStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := chi.URLParam(r, "name")
		if name == "" {
			httpx.ErrorReq(w, r, http.StatusBadRequest, "plugin name is required")
			return
		}
		if store == nil {
			httpx.ErrorReq(w, r, http.StatusServiceUnavailable, "plugin configuration store unavailable")
			return
		}

		cfg, err := store.Get(r.Context(), name)
		if errors.Is(err, domain.ErrNotFound) {
			// The editor reads 404 as "no stored configuration" and falls back
			// to the schema defaults, so this is a normal answer, not a fault.
			httpx.ErrorReq(w, r, http.StatusNotFound, "no stored configuration for plugin: "+name)
			return
		}
		if err != nil {
			httpx.StoreError(w, r, err, "failed to load plugin configuration")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		respond(w, http.StatusOK, cfg)
	}
}

// pluginConfigSaveHandler replaces a plugin's stored configuration.
// PUT /api/admin/plugins/{name}/config
// Body: a JSON object of configuration keys.
// Audited with the stored configuration before and after, credentials masked.
func pluginConfigSaveHandler(store *db.PluginConfigStore, provider PluginSchemaProvider, reloader PluginConfigReloader, host core.Host) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := chi.URLParam(r, "name")
		if name == "" {
			httpx.ErrorReq(w, r, http.StatusBadRequest, "plugin name is required")
			return
		}
		if store == nil {
			httpx.ErrorReq(w, r, http.StatusServiceUnavailable, "plugin configuration store unavailable")
			return
		}
		// Refuse to store configuration for a plugin that declares no schema:
		// the keys would be unreadable by anything and the editor would show an
		// operator settings that do nothing.
		var schema map[string]any
		if provider != nil {
			schema = provider.PluginSchema(name)
		}
		if schema == nil {
			httpx.ErrorReq(w, r, http.StatusNotFound, "no configuration schema for plugin: "+name)
			return
		}

		var cfg map[string]any
		if err := jsonpool.DecodeJSON(r.Body, &cfg); err != nil {
			httpx.ErrorReq(w, r, http.StatusBadRequest, "configuration must be a JSON object")
			return
		}
		if cfg == nil {
			httpx.ErrorReq(w, r, http.StatusBadRequest, "configuration must be a JSON object")
			return
		}

		// The resolver ignores a stored value for an operator-only key, so
		// accepting one would show a setting that never takes effect.
		for key := range cfg {
			if core.IsOperatorOnlyKey(key) {
				httpx.ErrorReq(w, r, http.StatusUnprocessableEntity,
					"this setting is set only by the operator, through an environment variable or the configuration file")
				return
			}
		}
		// Every plugin's stored keys are merged into one configuration that
		// every plugin reads, so a key the named plugin does not declare would
		// set another plugin's setting from a screen that never shows it.
		if undeclared := undeclaredKeys(schema, cfg); len(undeclared) > 0 {
			httpx.ErrorReq(w, r, http.StatusUnprocessableEntity,
				"not a setting of plugin "+name+": "+strings.Join(undeclared, ", "))
			return
		}

		before := storedConfig(r, store, name)
		if err := store.Set(r.Context(), name, cfg, actorID(r)); err != nil {
			if errors.Is(err, db.ErrNoSealer) {
				httpx.ErrorReq(w, r, http.StatusPreconditionFailed,
					"cannot store a credential without an encryption key: set ENCRYPTION_KEY")
				return
			}
			httpx.StoreError(w, r, err, "failed to save plugin configuration")
			return
		}
		applySave(r.Context(), store, reloader)

		// Read back rather than echoing the request: what was submitted holds
		// credentials in the clear, and the stored form is what the next reader
		// will see.
		saved, err := store.Get(r.Context(), name)
		auditConfigWrite(r, host, "plugin.config.update", name, before, saved)
		if err != nil {
			httpx.StoreError(w, r, err, "failed to save plugin configuration")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		respond(w, http.StatusOK, saved)
	}
}

// undeclaredKeys returns, sorted, the keys of cfg that schema does not list
// among its properties.
func undeclaredKeys(schema, cfg map[string]any) []string {
	props, _ := schema["properties"].(map[string]any)
	var out []string
	for key := range cfg {
		if _, ok := props[key]; !ok {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

// pluginConfigResetHandler drops a plugin's stored configuration, returning it
// to the defaults declared by its schema.
// POST /api/admin/plugins/{name}/config/reset
// Audited with the stored configuration it dropped, credentials masked.
func pluginConfigResetHandler(store *db.PluginConfigStore, provider PluginSchemaProvider, reloader PluginConfigReloader, host core.Host) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := chi.URLParam(r, "name")
		if name == "" {
			httpx.ErrorReq(w, r, http.StatusBadRequest, "plugin name is required")
			return
		}
		if store == nil {
			httpx.ErrorReq(w, r, http.StatusServiceUnavailable, "plugin configuration store unavailable")
			return
		}
		before := storedConfig(r, store, name)
		if err := store.Delete(r.Context(), name); err != nil {
			httpx.StoreError(w, r, err, "failed to reset plugin configuration")
			return
		}
		applySave(r.Context(), store, reloader)
		auditConfigWrite(r, host, "plugin.config.reset", name, before, nil)
		w.Header().Set("Cache-Control", "no-store")
		respond(w, http.StatusOK, schemaDefaults(provider, name))
	}
}

// storedConfig is a stored configuration as an audit entry records it: the
// store's masked read, so a credential is the mask. A configuration never
// saved, or one the store cannot read, is nil.
func storedConfig(r *http.Request, store *db.PluginConfigStore, name string) map[string]any {
	cfg, err := store.Get(r.Context(), name)
	if err != nil {
		return nil
	}
	return cfg
}

// auditConfigWrite records a stored configuration's change, filed under the
// tenant whose row it is, as an account change is.
func auditConfigWrite(r *http.Request, host core.Host, action, name string, before, after map[string]any) {
	if host == nil {
		return
	}
	var b, a any
	if before != nil {
		b = auditedConfig(before)
	}
	if after != nil {
		a = auditedConfig(after)
	}
	compliance.RecordAuditWithState(r.Context(), host, action, "plugin_config", name, reqparse.RemoteIP(r), r.UserAgent(), b, a)
}

// auditedConfig is a stored configuration as an audit entry holds it. The
// store masks what core.IsSecretKey names, and its suffix rule needs a prefix
// before the credential word, so a plugin setting named only password or token
// reaches here in the clear. The entry masks that bare word as well.
// IsSecretKey itself stays narrow, because it also decides what the store
// seals and what a plugin may read through Config.
func auditedConfig(cfg map[string]any) map[string]any {
	out := make(map[string]any, len(cfg))
	for key, val := range cfg {
		if val != "" && (core.IsSecretKey(key) || core.IsSecretKey("_"+key)) {
			val = db.SecretMask
		}
		out[key] = val
	}
	return out
}

// schemaDefaults extracts the default value of every property a plugin's config
// schema declares. Returns an empty object when the plugin declares no schema.
func schemaDefaults(provider PluginSchemaProvider, name string) map[string]any {
	out := map[string]any{}
	if provider == nil {
		return out
	}
	schema := provider.PluginSchema(name)
	if schema == nil {
		return out
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return out
	}
	for key, raw := range props {
		prop, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if def, ok := prop["default"]; ok {
			out[key] = def
		}
	}
	return out
}

// applyLimit bounds reading the stored settings back after a save.
const applyLimit = 10 * time.Second

// installMu and reloadMu each let one of their step run at a time. Two that
// overlap, such as a save here and one another replica reports, could
// otherwise finish in the wrong order and leave the older values in place. A
// plugin can take a while to rebuild a client, so the values of a later save
// do not wait for it.
var installMu, reloadMu sync.Mutex

// SaveListener is a PluginConfigReloader that hears of every save, before the
// plugins reload. applied says whether this process installed the new values.
type SaveListener interface {
	SettingsSaved(ctx context.Context, applied bool)
}

// applySave applies a save that was just committed here.
//
// It is detached from the request, so a browser that gave up on the response
// does not leave the engine on the old values or cancel a plugin that is
// rebuilding a client. A failure is logged and not returned: the write
// succeeded and the value is stored. Reporting the save as failed would invite
// an operator to submit it again.
func applySave(ctx context.Context, store *db.PluginConfigStore, reloader PluginConfigReloader) {
	ctx = engine.Detach(ctx)
	err := InstallStoredConfig(ctx, store)
	if l, ok := reloader.(SaveListener); ok {
		l.SettingsSaved(ctx, err == nil)
	}
	if err == nil {
		ReloadPlugins(ctx, reloader)
	}
}

// InstallStoredConfig reinstalls the operator-set layer after a change so the
// running engine serves the new values. It answers whether the stored values
// could be read.
func InstallStoredConfig(ctx context.Context, store *db.PluginConfigStore) error {
	installMu.Lock()
	defer installMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, applyLimit)
	defer cancel()
	_, err := config.RefreshAdminLayer(ctx, store)
	if err != nil {
		slog.ErrorContext(ctx, "stored configuration could not be read, so the running engine keeps the previous one", "err", err)
	}
	return err
}

// ReloadPlugins has the plugins rebuild what they derived from the installed
// values. One that fails keeps what it had, which is logged.
func ReloadPlugins(ctx context.Context, reloader PluginConfigReloader) {
	reloadMu.Lock()
	defer reloadMu.Unlock()
	if reloader == nil {
		return
	}
	reloaded, errs := reloader.ReloadConfig(ctx)
	for _, err := range errs {
		slog.ErrorContext(ctx, "plugin kept its previous configuration after a reload failure", "err", err)
	}
	if reloaded > 0 {
		slog.InfoContext(ctx, "plugins reloaded configuration", "count", reloaded)
	}
}
