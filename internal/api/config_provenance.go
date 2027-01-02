package api

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"

	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/jsonpool"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// Configuration provenance.
//
// A setting can arrive from an environment variable, the YAML tree, or the
// admin UI, and only the last of those is editable here. Without a way to ask
// which, the UI has to offer every field as editable and let the operator
// discover by experiment that the value they saved is being overridden. This
// endpoint answers where each setting comes from so a pinned one can be shown
// read-only with its origin named.

// configSettingResponse is one setting and where it came from.
type configSettingResponse struct {
	Key    string `json:"key"`
	Source string `json:"source"`

	// Value is omitted for credentials, which are never disclosed.
	Value string `json:"value,omitempty"`

	// Origin locates a file-sourced setting as "lyeve.yaml:42".
	Origin string `json:"origin,omitempty"`

	// Editable reports whether saving this key through the admin API will have
	// any effect.
	Editable bool `json:"editable"`

	// PinnedBy says why the key is not editable, and is omitted for one that
	// is: "operator" for a key only the deployment may set, "env_only" for one
	// the engine reads from the environment alone, "boot" for one it reads
	// before the stored settings load, "env" for one an environment variable
	// holds and "file" for one the configuration file does.
	PinnedBy string `json:"pinned_by,omitempty"`

	// Secret marks a key whose value is withheld, so the UI renders a
	// write-only field rather than an empty one.
	Secret bool `json:"secret,omitempty"`

	// ReadAtStart marks a setting the engine reads only while it starts, so a
	// value saved for it applies at the next start.
	ReadAtStart bool `json:"read_at_start,omitempty"`

	// Description says what the setting does, and Default what applies when
	// no layer sets it. Both are empty for a key that neither the engine nor a
	// running plugin describes.
	Description string `json:"description,omitempty"`
	Default     string `json:"default,omitempty"`
}

type configProvenanceResponse struct {
	Settings []configSettingResponse `json:"settings"`
	Counts   map[string]int          `json:"counts"`

	// Suppressed names settings a lower layer supplies that an empty
	// environment variable pins to empty. It is usually a leftover .env entry.
	Suppressed []string `json:"suppressed,omitempty"`
}

// configProvenanceHandler reports where every known setting comes from.
// GET /api/admin/config
func configProvenanceHandler(schemas PluginSchemaProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		resolver := config.ActiveResolver()

		resolutions := resolver.Provenance()
		declared := pluginSettingDocs(schemas)
		out := configProvenanceResponse{
			Settings: make([]configSettingResponse, 0, len(resolutions)),
			Counts:   map[string]int{},
		}
		for _, res := range resolutions {
			item := settingResponse(res, declared)
			out.Settings = append(out.Settings, item)
			out.Counts[item.Source]++
		}
		out.Suppressed = resolver.BlankedKeys()

		w.Header().Set("Cache-Control", "no-store")
		respond(w, http.StatusOK, out)
	}
}

// settingResponse renders one resolution, withholding the value of a
// credential so a read never discloses one. The engine's own description
// stands for a key it describes, and declared answers for the rest.
func settingResponse(res config.Resolution, declared map[string]config.SettingDoc) configSettingResponse {
	secret := core.IsSecretKey(res.Key)
	item := configSettingResponse{
		Key:         res.Key,
		Source:      res.From.String(),
		Origin:      res.Origin,
		Editable:    res.Overridable,
		PinnedBy:    pinnedBy(res),
		Secret:      secret,
		ReadAtStart: res.ReadAtStart,
	}
	if !secret {
		item.Value = res.Value
	}
	doc, ok := config.DescribeSetting(res.Key)
	if !ok {
		doc = declared[res.Key]
	}
	item.Description = doc.Description
	item.Default = doc.Default
	return item
}

// pluginSettingDocs is what running plugins say about their own settings,
// keyed by the name each one resolves to. When two plugins declare one key, the
// first to describe it is heard.
func pluginSettingDocs(schemas PluginSchemaProvider) map[string]config.SettingDoc {
	if schemas == nil {
		return nil
	}
	resolver := config.ActiveResolver()
	docs := map[string]config.SettingDoc{}
	for _, schema := range schemas.PluginSchemas() {
		props, _ := schema["properties"].(map[string]any)
		for name, raw := range props {
			prop, _ := raw.(map[string]any)
			description, _ := prop["description"].(string)
			key := resolver.Resolve(name).Key
			if _, taken := docs[key]; taken || description == "" {
				continue
			}
			docs[key] = config.SettingDoc{Description: description, Default: defaultText(prop["default"])}
		}
	}
	return docs
}

// defaultText is a schema's default as an operator would type it.
func defaultText(v any) string {
	switch d := v.(type) {
	case nil:
		return ""
	case string:
		return d
	case float64:
		return strconv.FormatFloat(d, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

// configSaveRequest is a set of engine settings to store in the admin layer.
type configSaveRequest struct {
	Values map[string]any `json:"values"`
}

// configSaveHandler stores engine settings in the admin layer.
// PUT /api/admin/config
//
// Only a key the resolver reports as editable is accepted. A key the
// environment sets, one pinned by the configuration file without the
// !overridable tag, or one the engine reads before the stored settings load or
// from the environment alone, is refused and named in the response: storing it
// would leave the operator looking at a saved value the engine never reads.
//
// Each save is audited with the stored settings before and after it, as the
// store reads them, so a credential appears as the mask.
func configSaveHandler(store *db.PluginConfigStore, schemas PluginSchemaProvider, reloader PluginConfigReloader, host core.Host) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if store == nil {
			httpx.ErrorReq(w, r, http.StatusServiceUnavailable, "configuration store unavailable")
			return
		}

		var req configSaveRequest
		if err := jsonpool.DecodeJSON(r.Body, &req); err != nil || req.Values == nil {
			httpx.ErrorReq(w, r, http.StatusBadRequest, "body must be a JSON object with a values field")
			return
		}
		if len(req.Values) == 0 {
			httpx.ErrorReq(w, r, http.StatusBadRequest, "no settings submitted")
			return
		}

		resolver := config.ActiveResolver()
		accepted := make(map[string]any, len(req.Values))
		var refused []configRefusal
		for key, value := range req.Values {
			res := resolver.Resolve(key)
			if res.Key == "" {
				refused = append(refused, configRefusal{Key: key, Reason: "not a settable name"})
				continue
			}
			if !res.Overridable {
				refused = append(refused, configRefusal{
					Key:    res.Key,
					Reason: overrideRefusalReason(res),
					Origin: res.Origin,
				})
				continue
			}
			accepted[res.Key] = value
		}
		if len(accepted) == 0 {
			w.Header().Set("Cache-Control", "no-store")
			respond(w, http.StatusConflict, configSaveResponse{Refused: refused})
			return
		}

		// Merged onto what is already stored rather than replacing it: a save
		// carries the fields one screen edited, and a concurrent save of other
		// keys must survive it.
		prior, err := store.Merge(r.Context(), config.CoreSettingsOwner, accepted, actorID(r))
		if err != nil {
			if errors.Is(err, db.ErrNoSealer) {
				httpx.ErrorReq(w, r, http.StatusPreconditionFailed,
					"cannot store a credential without an encryption key: set ENCRYPTION_KEY")
				return
			}
			httpx.StoreError(w, r, err, "failed to save settings")
			return
		}
		applySave(r.Context(), store, reloader)
		auditConfigWrite(r, host, "config.update", config.CoreSettingsOwner, prior, storedConfig(r, store, config.CoreSettingsOwner))

		// Report where each saved key now resolves from. A key that still reads
		// from a higher layer would otherwise look applied.
		out := configSaveResponse{Refused: refused}
		declared := pluginSettingDocs(schemas)
		for key := range accepted {
			out.Saved = append(out.Saved, settingResponse(config.ActiveResolver().Resolve(key), declared))
		}
		sort.Slice(out.Saved, func(i, j int) bool { return out.Saved[i].Key < out.Saved[j].Key })

		w.Header().Set("Cache-Control", "no-store")
		respond(w, http.StatusOK, out)
	}
}

// configRefusal names a key that was not stored, and why.
type configRefusal struct {
	Key    string `json:"key"`
	Reason string `json:"reason"`
	Origin string `json:"origin,omitempty"`
}

type configSaveResponse struct {
	Saved   []configSettingResponse `json:"saved,omitempty"`
	Refused []configRefusal         `json:"refused,omitempty"`
}

// Why the admin layer may not set a key, as the listing sends it.
const (
	pinnedByOperator = "operator"
	pinnedByEnvOnly  = "env_only"
	pinnedByBoot     = "boot"
	pinnedByEnv      = "env"
	pinnedByFile     = "file"
)

// pinnedBy is what keeps the admin layer from setting a key, empty for a key
// it may set. A key nothing in the deployment can open comes first, because
// the opt-in for the layer that holds it would change nothing.
func pinnedBy(res config.Resolution) string {
	switch {
	case res.Overridable:
		return ""
	case res.OperatorOnly:
		return pinnedByOperator
	case res.EnvOnly:
		return pinnedByEnvOnly
	case res.BeforeAdmin:
		return pinnedByBoot
	case res.From == config.SourceEnv:
		return pinnedByEnv
	default:
		return pinnedByFile
	}
}

// overrideRefusalReason explains which layer holds a key the admin layer may
// not set, in the operator's terms rather than the resolver's.
func overrideRefusalReason(res config.Resolution) string {
	switch pinnedBy(res) {
	case pinnedByOperator:
		return "set only by the operator, through an environment variable or the configuration file"
	case pinnedByEnvOnly:
		return "never read from the stored settings. Set the environment variable and restart the engine"
	case pinnedByBoot:
		return "read before the stored settings load. Set it with an environment variable or in the configuration file"
	case pinnedByEnv:
		// Name the way out: the opt-in and where it is declared.
		return "set by an environment variable. Name it in " + config.OverridableEnvKey + " to edit it here"
	default:
		return "pinned by the configuration file. Add the !overridable tag to edit it here"
	}
}
