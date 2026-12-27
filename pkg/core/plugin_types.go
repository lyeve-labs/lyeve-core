package core

import (
	"context"
	"io/fs"
)

// Plugin is the contract every plugin implements. A plugin is registered
// via RegisterPlugin from its package's init() function. The runtime decides
// which plugins to activate from the entitlement the license verifier grants
// and the LYEVE_PLUGINS env.
//
// The activation matrix is:
//
//	COMPILED  &  ENTITLED  &  REQUESTED  =  ACTIVE
//
//	COMPILED - plugin imported by this binary's main package (init() ran)
//	ENTITLED - the configured license verifier grants the name, or it needs no license
//	REQUESTED - plugin name appears in LYEVE_PLUGINS env (or env unset = all entitled)
//
// Plugins that aren't in all three sets remain registered but inert.
type Plugin interface {
	// Name returns the plugin's identifier, such as "my-plugin". The
	// entitlement check and LYEVE_PLUGINS both name the plugin by it.
	Name() string

	// Start initializes the plugin against the host and begins serving. It
	// should return when the plugin is ready, or an error if startup fails.
	// Long-lived workers should be spawned as goroutines from inside Start.
	//
	// The provided context is the runtime's lifetime. When it cancels, the
	// runtime calls Stop. Plugins should also propagate ctx to their workers.
	Start(ctx context.Context, host Host) error

	// Stop gracefully drains the plugin. The runtime calls this on shutdown.
	// Plugins should release resources, finish in-flight work, and return.
	Stop(ctx context.Context) error
}

// PluginFactory constructs a fresh Plugin instance. The runtime calls this
// once per process during Activate. The returned Plugin is owned by the
// runtime for its remaining lifetime.
type PluginFactory func() Plugin

// PluginDependency describes a required peer plugin.
type PluginDependency struct {
	Name       string `json:"name"`
	MinVersion string `json:"min_version,omitempty"`
	MaxVersion string `json:"max_version,omitempty"`
}

// Depender is an optional interface a Plugin can implement to declare
// its required peer plugins.
type Depender interface {
	Dependencies() []PluginDependency
}

// MigrationDeclarer is an optional interface a Plugin implements to name the
// migration trees it applies with PluginMigrate. The engine reads it from an
// instance that has never started, so the operator's mark-applied repair finds
// a plugin's scripts and bookkeeping table without booting the plugin.
type MigrationDeclarer interface {
	MigrationTrees() []MigrationTree
}

// MigrationTree is one set of migration scripts, laid out as PluginMigrate
// reads them, and the bookkeeping table it records them in.
type MigrationTree struct {
	Table string
	Files fs.FS
}

// Capability is a bitmask describing what a plugin is allowed to do.
// Plugins declare capabilities at registration time via RegisterPluginWithCaps.
// The engine wraps each plugin's Host with a ScopedHost that checks the
// granted caps before delegating to the real engine host. The grant is the
// host capability policy's entry for the plugin narrowed by its declaration,
// or the declaration alone when the policy has no entry. A declaration does
// not narrow the role capabilities in CapRoles, nor CapSessionSign,
// CapSessionKey and CapMemberSession.
//
// CapDBWrite implies CapDBRead.
// A plugin that registers via RegisterPlugin declares nothing, so it gets the
// policy's entry for its name, or no capabilities when there is none.
type Capability uint32

const (
	// CapDBRead grants read-only database access via Querier and QuerierRO.
	CapDBRead Capability = 1 << iota // read-only database access (Querier, QuerierRO)
	// CapDBWrite grants read-write database access. Implies CapDBRead.
	CapDBWrite // read-write database access (implies DBRead)
	// CapRawDB grants access to *sql.DB for migration use. PRIVILEGED.
	CapRawDB // access to *sql.DB for Migrate (PRIVILEGED)
	// CapConfigSecret allows reading secret config keys.
	CapConfigSecret // read secret config keys
	_               // reserved, so every capability after it has a fixed value
	// CapHooks allows publishing and subscribing to hook events.
	CapHooks // publish/subscribe to hook events
	// CapRoutes allows registering HTTP routes.
	CapRoutes // register HTTP routes
	// CapAdmin grants access to admin-only endpoints. PRIVILEGED.
	CapAdmin // admin-only endpoints (PRIVILEGED)
	// CapSchema grants schema DDL operations (Apply, Delete, ApplyPending),
	// and RegisterSchemaEngine. The engine it registers serves every content
	// read and write, so it is held to the grant that already reshapes every
	// content table.
	CapSchema // schema DDL operations (Apply/Delete/ApplyPending), RegisterSchemaEngine
	// CapFlowRegistry grants FlowRegistry(): the node and trigger types every
	// started plugin contributes. Only the plugin that runs flows reads it,
	// and only that plugin registers the flow definition validator and the
	// flow invoker the other plugins fetch. Contributing types needs no
	// grant, because a contribution is the plugin offering something and the
	// node runs under the plugin's own host.
	CapFlowRegistry // read the flow registry (FlowRegistry), register the flow validator and invoker
	// CapMetrics grants MetricsGatherer(): the engine's own registry, with
	// every tenant's request series in it. Only a plugin that exports the
	// instance's metrics reads it.
	CapMetrics // read the engine's metrics registry (MetricsGatherer)
	// CapConfigSectionsRead grants ConfigSections(): every plugin's
	// configuration section, which exports that plugin's secrets under a
	// sealer the caller supplies and applies a bundle to its tables. Only the
	// plugin that assembles a configuration bundle reads it. Registering a
	// section needs no grant, because a registration offers the plugin's own
	// configuration.
	CapConfigSectionsRead // read every registered configuration section (ConfigSections)

	// Each capability from here to CapTenantRateLimit appoints a plugin to
	// supply a host role, a service the engine and every other plugin use,
	// through the role's registrar on ScopedHost. Without it the registrar
	// refuses a registration and a clear alike, so no other plugin can
	// replace the service or take it away.

	// CapPermissionChecker grants RegisterPermissionChecker. The checker
	// decides every access rule on the install.
	CapPermissionChecker // register the permission checker
	// CapEmailSender grants RegisterEmailSender. Every plugin's transactional
	// mail goes out through the sender.
	CapEmailSender // register the email sender
	// CapContentLocalizer grants RegisterContentLocalizer. The localizer
	// rewrites every content read that names a locale.
	CapContentLocalizer // register the content localizer
	// CapContentEntryWriter grants RegisterContentEntryWriter. An import
	// saves its entries through the writer.
	CapContentEntryWriter // register the content entry writer
	// CapRecordRevisionStore grants RegisterRecordRevisionStore. The store
	// keeps and serves the content API's revisions.
	CapRecordRevisionStore // register the record revision store
	// CapStorage grants SetStorage. Every upload lands in the storage it
	// sets.
	CapStorage // set the storage backend
	// CapUserProvisioner grants SetUserProvisioner. The provisioner creates
	// accounts at single sign-on.
	CapUserProvisioner // set the single sign-on user provisioner
	// CapMediaLibrary grants RegisterMediaLibrary. A plugin that lets a
	// person pick or add files where they edit lists, uploads and publishes
	// them through the library.
	CapMediaLibrary // register the media library
	// CapTenantRateLimit grants RegisterTenantRateLimitResolver. The
	// resolver decides how many requests each tenant's callers may send.
	CapTenantRateLimit // register the tenant rate limit resolver

	// CapSessionSign grants SignSessionToken: a session for any active
	// account, which is a sign-in as that account. Only the plugins whose job
	// is sign-in hold it. Like a role it comes from the policy entry alone,
	// because a declaration written before signing had a capability would
	// otherwise take sign-in from the plugin that serves it.
	CapSessionSign // sign a session for an account (SignSessionToken)

	// CapSessionKey grants jwt_secret and jwt_secrets through Secret and
	// Secrets, beside CapConfigSecret. The secret signs and verifies sessions
	// on an install that signs with HMAC, so a plugin holding it can sign a
	// session for any account in any tenant. Like CapSessionSign it comes from
	// the policy entry alone, because the plugins that read the secret
	// declared their reach before it had a capability of its own.
	CapSessionKey // read the session signing secret (jwt_secret, jwt_secrets)

	// CapStepUp grants CheckStepUp: a check of a password or an
	// authenticator code for the account the request's session names. A
	// wrong answer counts against that account's sign-in lockouts, and the
	// session claims are a value any plugin can set on its own request, so
	// only the plugin that asks the owner to confirm a sensitive action holds
	// it.
	CapStepUp // check a step-up answer for the session's account (CheckStepUp)

	// CapTenantRoles grants TenantRoles: the roles any account holds in any
	// tenant. It reads who may act where across the install, so only the
	// plugin that re-checks the person behind a long-lived grant holds it.
	CapTenantRoles // read an account's roles in a tenant (TenantRoles)

	// CapPasskeyRevoke grants RevokePasskeys: removing every passkey of any
	// account, which locks its owner out of a passkey sign-in. Only the
	// plugin that resets a password holds it. Like CapStepUp it grants reach
	// and not the role: the plugin that stores passkeys supplies the role
	// with no grant.
	CapPasskeyRevoke // remove an account's passkeys (RevokePasskeys)

	// CapMemberSession grants MemberSessions: signing in, renewing and ending
	// the sessions of the people who sign in to a built site, and setting
	// their passwords. It grants OrganizationSource too, whose Join gives a
	// member the rows of an organization. Only the plugin that serves a site's
	// member routes holds it. Like CapSessionSign it comes from the policy
	// entry alone.
	CapMemberSession // sign a site's members in (MemberSessions), add one to an organization (OrganizationSource)

	// CapAll names every capability. PluginCaps reports it for a plugin that
	// registered via RegisterPlugin, because a declaration of nothing narrows
	// no policy ceiling. It is not that plugin's grant (see plugin.CapPolicy).
	CapAll Capability = CapDBRead | CapDBWrite | CapRawDB | CapConfigSecret |
		CapHooks | CapRoutes | CapAdmin | CapSchema | CapFlowRegistry | CapMetrics |
		CapConfigSectionsRead | CapRoles | CapSessionSign | CapSessionKey | CapStepUp | CapTenantRoles | CapPasskeyRevoke |
		CapMemberSession

	// CapRoles is every capability that does nothing but appoint a plugin to
	// a host role. A declaration narrows what a plugin reaches and never
	// these. The build's table gives each one to the plugin that supplies the
	// role, and a declaration written before the role had a capability would
	// otherwise take the role from that plugin. The schema engine and the
	// flow roles hang on CapSchema and CapFlowRegistry, which also grant
	// reach, so a declaration narrows those as it always has.
	CapRoles Capability = CapPermissionChecker | CapEmailSender | CapContentLocalizer |
		CapContentEntryWriter | CapRecordRevisionStore | CapStorage | CapUserProvisioner | CapMediaLibrary |
		CapTenantRateLimit
)

// Has reports whether this capability set includes c.
// CapDBWrite implies CapDBRead.
func (c Capability) Has(need Capability) bool {
	if c&need != 0 {
		return true
	}
	if need == CapDBRead && c&CapDBWrite != 0 {
		return true
	}
	return false
}
