package plugin

import "github.com/lyeve-labs/lyeve-core/pkg/core"

// ConfigSchemaProvider is an optional interface plugins implement to expose
// a JSON Schema representation of their configuration struct. The runtime
// detects it after Start(), or once Start() has failed, and serves it via
// GET /api/admin/plugins/{name}/schema so the admin dashboard can auto-
// generate configuration forms without hard-coding plugin knowledge.
// GET /api/admin/config carries each property's description and default beside
// the setting it names.
type ConfigSchemaProvider interface {
	core.Plugin

	// ConfigSchema returns a JSON Schema document describing the plugin's
	// configuration struct. Return nil if the plugin has no configuration.
	// The runtime also asks an instance it never starts, for a plugin whose
	// Start failed, so the answer must not depend on Start.
	ConfigSchema() map[string]any
}
