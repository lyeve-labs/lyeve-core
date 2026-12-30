package main

import "github.com/lyeve-labs/lyeve-core/pkg/core"

// capPolicy is the most each plugin of this build may reach through its host.
// The engine grants a plugin its entry narrowed by what the plugin declared
// through RegisterPluginWithCaps, so a plugin can drop a capability but never
// gain one. A plugin with no entry gets only what it declared, and nothing
// when it declared nothing.
//
// An entry holds a capability only when the plugin exercises it. The secret
// grant, core.CapConfigSecret, is held by the plugins that read secrets: the
// identity providers, storage, the integrations and the model clients. The
// rest cannot reach the JWT secret, the encryption key, the API key pepper or
// the keystore. No entry holds core.CapAdmin.
//
// Each grant beyond the database and routes is held for one reason:
//
//   - core.CapConfigSecret, because the plugin seals or reads a credential it
//     stores.
//   - core.CapHooks, because the plugin publishes or subscribes to an event
//     another plugin or a flow acts on. Without it the scoped host answers
//     with a bus that delivers nothing.
//   - core.CapConfigSectionsRead, because the plugin assembles a
//     configuration bundle. A section exports its owner's secrets under the
//     sealer its caller supplies, so only that plugin holds it.
//   - a role capability (core.CapRoles), because the plugin supplies that
//     host role: permissions the permission checker, email the email sender,
//     localization the content localizer, content the entry writer and the
//     revision store, storage the storage backend, scim the user
//     provisioner, media the media library. Each is held by that one plugin,
//     and the role's registrar refuses every other. The schema engine and the flow roles need
//     core.CapSchema and core.CapFlowRegistry, which schema and flow hold.
//   - core.CapSessionSign, because the plugin signs a user in: magic-link,
//     mfa, oauth and saml. A session it signs acts as the account it names.
//   - core.CapSessionKey, because the plugin reads the session signing
//     secret: to verify a session or a token it issued, or to open a value
//     sealed under a key derived from that secret. CapConfigSecret alone
//     serves every other secret and never this one.
//   - core.CapStepUp, because the plugin asks the person at a session for
//     the account's password or an authenticator code before a sensitive
//     action: analytics, before it hands a person their own data export,
//     mfa, before a session that did not sign in recently adds the account's
//     first second factor, builder, before a person approves a builder
//     connection, apikey, before it creates an API key, scim, before it
//     issues a provider's bearer token, multitenant, before it deletes a
//     tenant, and oauth and saml, before they save an identity provider.
//   - core.CapPasskeyRevoke, because the plugin removes an account's
//     passkeys: password-reset, at a reset, so a passkey added from a stolen
//     session stops signing in once the password changes.
//   - core.CapTenantRoles, because the plugin acts for a person long after
//     their session ended and re-checks the roles they hold in the tenant
//     on every call: builder, for each call a connection signs, and
//     data-export, for each scheduled export it runs as the account that
//     saved it.
//   - core.CapMemberSession, because the plugin serves the routes a built
//     site's members sign in through: builder. It signs in accounts that hold
//     the site member role alone, and no staff account.
var capPolicy = map[string]core.Capability{
	"ab-testing":           core.CapDBWrite | core.CapRawDB | core.CapRoutes,
	"ai":                   core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret | core.CapSessionKey,
	"analytics":            core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes | core.CapConfigSecret | core.CapStepUp,
	"apianalytics":         core.CapDBWrite | core.CapRawDB | core.CapRoutes,
	"apikey":               core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapStepUp,
	"audit":                core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret,
	"builder":              core.CapDBWrite | core.CapRawDB | core.CapSchema | core.CapHooks | core.CapRoutes | core.CapConfigSecret | core.CapStepUp | core.CapTenantRoles | core.CapMemberSession,
	"bulk-import":          core.CapDBWrite | core.CapRawDB | core.CapSchema | core.CapHooks | core.CapRoutes,
	"cache":                core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes | core.CapConfigSecret,
	"captcha":              core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret | core.CapSessionKey,
	"cluster":              core.CapDBWrite | core.CapRawDB | core.CapRoutes,
	"content":              core.CapDBWrite | core.CapRawDB | core.CapSchema | core.CapRoutes | core.CapHooks | core.CapContentEntryWriter | core.CapRecordRevisionStore,
	"cron":                 core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes | core.CapConfigSecret,
	"data-export":          core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapTenantRoles,
	"data-residency":       core.CapDBWrite | core.CapRawDB | core.CapRoutes,
	"device-fingerprint":   core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes | core.CapConfigSecret,
	"email":                core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes | core.CapConfigSecret | core.CapEmailSender | core.CapSessionKey,
	"error-tracking":       core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes | core.CapConfigSecret,
	"events":               core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes,
	"flow":                 core.CapDBRead | core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes | core.CapConfigSecret | core.CapFlowRegistry,
	"goroutine-engine":     core.CapRawDB | core.CapRoutes,
	"graphql":              core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes,
	"grpc":                 core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapConfigSecret | core.CapSessionKey,
	"idempotency":          core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret,
	"localization":         core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapHooks | core.CapContentLocalizer,
	"logging":              core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes | core.CapConfigSecret,
	"magic-link":           core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret | core.CapSessionSign | core.CapSessionKey,
	"mcp":                  core.CapDBWrite | core.CapRawDB | core.CapRoutes,
	"media":                core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret | core.CapMediaLibrary,
	"messagebroker":        core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes | core.CapConfigSecret,
	"mfa":                  core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret | core.CapSessionSign | core.CapSessionKey | core.CapStepUp,
	"multitenant":          core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes | core.CapConfigSecret | core.CapSessionKey | core.CapStepUp,
	"oauth":                core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret | core.CapSessionSign | core.CapSessionKey | core.CapStepUp,
	"password-reset":       core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret | core.CapPasskeyRevoke,
	"permissions":          core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapPermissionChecker,
	"pii-mask":             core.CapDBWrite | core.CapRawDB | core.CapRoutes,
	"profiler":             core.CapRoutes,
	"query-monitor":        core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret,
	"rate-limit":           core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret | core.CapTenantRateLimit,
	"realtime":             core.CapDBRead | core.CapRawDB | core.CapHooks | core.CapRoutes | core.CapConfigSecret,
	"recommendations":      core.CapDBWrite | core.CapRawDB | core.CapRoutes,
	"request-capture":      core.CapDBWrite | core.CapRawDB | core.CapRoutes,
	"review":               core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes,
	"saml":                 core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret | core.CapSessionSign | core.CapSessionKey | core.CapStepUp,
	"schema":               core.CapDBWrite | core.CapRawDB | core.CapSchema | core.CapHooks | core.CapRoutes | core.CapConfigSectionsRead,
	"scim":                 core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapUserProvisioner | core.CapStepUp,
	"search":               core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes | core.CapConfigSecret,
	"storage":              core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret | core.CapStorage | core.CapSessionKey,
	"synthetic-monitoring": core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret,
	"telemetry":            core.CapDBWrite | core.CapRawDB | core.CapRoutes | core.CapConfigSecret | core.CapMetrics | core.CapSessionKey,
	"waf":                  core.CapDBWrite | core.CapRawDB | core.CapRoutes,
	"usage":                core.CapDBWrite | core.CapRawDB | core.CapRoutes,
	"webhook":              core.CapDBWrite | core.CapRawDB | core.CapHooks | core.CapRoutes | core.CapConfigSecret | core.CapSessionKey,
}
