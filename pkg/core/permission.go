package core

import (
	"context"
	"regexp"
	"slices"
	"strings"
)

// A rule is a role, a resource, the actions it grants and a field mask. The
// engine holds no rules. It declares the shape of one here and reads whatever
// checker a plugin registers, and it enforces RoleOnlyPermissionChecker when
// none does.
//
// A rule's resource is a schema name, "*" for every schema, or a resource of
// a kind a plugin registers with RegisterPermissionKind. A plugin's resources
// are governed through the same rules rather than a second set, so the plugin
// asks the registered checker whether a caller's roles allow an action on
// one, and the admin's Permissions page is where the rule is written. Every
// registered kind follows one set of rules, and a plugin resource is any
// resource of a registered kind.
//
// A content type is admin-by-default: an admin may do every action on it, and
// reads it unmasked, until a rule names admin on that schema or on "*". From
// then on the rule decides. A super admin is allowed everything, and every
// other role is refused until a rule grants it.

const (
	// RoleSuperAdmin is the role every authorization gate exempts: it is the
	// one role that can write a permission rule, so a fresh install with no
	// rules has to admit it or nobody could write the first one.
	RoleSuperAdmin = "super_admin"

	// RoleAdmin is allowed every action on a schema, on the wildcard and on a
	// resource of a kind registered with AdminByDefault, until a rule names it
	// for that resource. A rule naming it on "*" names it on every schema.
	RoleAdmin = "admin"

	// RoleSiteMember is the role of a person who signs in to a built site and
	// has no place in the console. The name is not "member", because an
	// install may already hold a custom role of that name, and its accounts
	// would lose the console on the upgrade.
	RoleSiteMember = "site_member"

	// PermissionResourceAll is the wildcard rule that applies to every
	// schema. It reaches schemas only, so a wildcard written for content never
	// widens into a grant on a plugin resource.
	PermissionResourceAll = "*"
)

// MemberOnly reports whether roles holds the site member role and nothing
// else. An account that signs in with such a list gets no engine session,
// because a session of any role reaches every route open to a signed-in
// caller. A list with no roles is not member only.
func MemberOnly(roles []string) bool {
	return len(roles) > 0 && !slices.ContainsFunc(roles, func(r string) bool { return r != RoleSiteMember })
}

// IsPluginPermissionResource reports whether resource belongs to a
// registered kind, as opposed to a schema or the wildcard. The checker treats
// every registered kind alike.
func IsPluginPermissionResource(resource string) bool {
	_, ok := permissionKindOf(resource)
	return ok
}

// GeneralPermissionResource returns the row consulted beside the resource's
// own: the wildcard for a schema, and the kind's General for a resource of a
// registered kind. For a General itself it is the resource, so a lookup
// lands on one row and never two.
func GeneralPermissionResource(resource string) string {
	if k, ok := permissionKindOf(resource); ok {
		return k.General
	}
	return PermissionResourceAll
}

// schemaNameRe is the identifier rule the schema engine holds every schema
// name to, so a rule resource outside it names a schema that can never exist.
var schemaNameRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`)

// ValidatePermissionResource reports whether resource may name a rule: the
// wildcard, a resource of a registered kind, or a schema name. A kind's
// prefix with no slug, or with one the kind refuses, is refused rather than
// stored as a schema name nobody will ever match, and so is a name no schema
// can carry. Schema names are not checked against the schemas that exist,
// because a rule may be written before its schema.
func ValidatePermissionResource(resource string) bool {
	if resource == PermissionResourceAll {
		return true
	}
	for _, k := range registeredPermissionKinds() {
		if slug, ok := strings.CutPrefix(resource, k.Prefix); ok {
			return k.ValidSlug(slug)
		}
	}
	return schemaNameRe.MatchString(resource)
}

// PermissionActionsFor returns the actions a rule on resource may grant.
// Every resource takes create, read, update and delete. A resource of a
// registered kind also takes the actions its kind names.
func PermissionActionsFor(resource string) []string {
	actions := []string{"create", "read", "update", "delete"}
	if k, ok := permissionKindOf(resource); ok {
		actions = append(actions, k.Actions...)
	}
	return actions
}

// ValidPermissionAction reports whether action may appear in a rule on
// resource.
func ValidPermissionAction(resource, action string) bool {
	for _, a := range PermissionActionsFor(resource) {
		if a == action {
			return true
		}
	}
	return false
}

// PermissionChecker answers whether a caller's roles allow an action on a
// resource. The plugin that owns the rules implements it over the store they
// live in, and registers it through PermissionCheckerRegistrar, so the
// engine's content handlers and a plugin governing its own resources read one
// answer and a rule written on the Permissions page governs a flow the way it
// governs a schema.
//
// The rules, in order: super_admin is always allowed, as at every other gate,
// because only a super_admin can write a rule and a fresh install has none.
// A role's rule for the resource that names the action grants it. For one
// resource of a registered kind the rule for that resource is consulted
// first and the rule for the kind's General second, and the more specific
// one wins outright, so a rule for one resource with no actions denies it.
// On a schema, on the wildcard and on a resource of a kind registered with
// AdminByDefault the admin role is allowed everything while no rule names
// admin for it, so an install that has written no rule still lets its admins
// manage its content and the plugin's resources. On a schema a rule names
// admin when it is written for admin on that schema or on "*". Any other role
// with no rule is refused. The wildcard "*" reaches schemas only.
//
// The error is a store failure and nothing else. A refusal is false with a
// nil error. A handler answers a store failure as 503 and a refusal as 403
// naming the action and resource, the shape the content handlers use.
type PermissionChecker interface {
	Allowed(ctx context.Context, roles []string, resource, action string) (bool, error)
}

// PermissionResourceRules is implemented by a registered PermissionChecker
// that keeps a rule store, so a plugin reaches it by asserting the checker it
// already reads. RoleOnlyPermissionChecker keeps no rules and does not
// implement it. A rule on a plugin resource belongs to the tenant it was
// written in, and the tenant is read from ctx.
//
// MoveResourceRules is for a rename: the tenant's rules on from move to to,
// and a rule every tenant shares on from is copied to to as the tenant's own
// where the tenant has none for that role, so the renamed resource keeps the
// access it had. DropResourceRules is for a delete: the tenant's rules on the
// resource go, so a later resource given the same slug starts clean. Both
// take one resource of a registered kind, never the kind's General, and
// leave other tenants' rules alone.
type PermissionResourceRules interface {
	MoveResourceRules(ctx context.Context, from, to string) error
	DropResourceRules(ctx context.Context, resource string) error
}

// PermissionCheckerRegistrar is implemented by the engine host and forwarded
// by ScopedHost. The plugin that owns the rules calls it when it starts with
// its checker, and again with nil when it stops, so authorization follows the
// plugin's lifecycle rather than the process.
//
// Registering nil does not leave the engine without an answer. The host falls
// back to RoleOnlyPermissionChecker, which answers as an install with no rules
// does.
//
// Through ScopedHost a registration needs CapPermissionChecker, and only the
// plugin that registered the checker may clear it. A refusal comes back as
// the error, which the plugin's Start should return or log, because the
// rules it owns are not enforced.
type PermissionCheckerRegistrar interface {
	RegisterPermissionChecker(c PermissionChecker) error
}

// PermissionCheckerProvider is implemented by the engine host and forwarded
// by ScopedHost. The engine's content handlers and any plugin that governs a
// resource read PermissionChecker() per request, never at Start.
//
// It never returns nil. With no rule engine registered it returns
// RoleOnlyPermissionChecker, so a caller has one answer to read and no nil
// branch that could be mistaken for a grant.
type PermissionCheckerProvider interface {
	PermissionChecker() PermissionChecker
}

// FieldMasker reports the fields a caller may not read. It is optional on a
// PermissionChecker: a checker with no field rules does not implement it, and
// a reader type-asserts for it rather than requiring it.
//
// The engine's content reads call it for every entry they serve. An empty
// result hides nothing. The error is a store failure and nothing else, and a
// read that cannot resolve its mask is answered 503 rather than served with
// fields the caller may not be allowed to see.
type FieldMasker interface {
	FieldMask(ctx context.Context, roles []string, resource string) ([]string, error)
}

// PermissionResourceLister answers Allowed for every resource of one kind in
// a single call. It is optional on a PermissionChecker, like FieldMasker. A
// caller type-asserts for it, and asks Allowed once per resource when the
// registered checker does not implement it.
//
// general is the kind's General, and a slug is the part of a resource's name
// after the kind's Prefix. When all is false the caller's roles allow the
// action on exactly the resources whose slugs are listed. When all is true
// they allow it on every resource of the kind except the ones listed: a super
// admin, a rule on general that grants the action and the admin default each
// answer that way, and a rule on one resource that refuses the action lists
// it.
//
// The answer for each resource is the one Allowed gives for it, with the
// tenant read from ctx the same way. A listed slug may name a resource that
// no longer exists, so the caller keeps only the slugs of resources it holds.
//
// The error is a store failure, or a general that names no registered kind.
// On a non-nil error all and slugs carry no answer, and the caller refuses
// rather than reading either one as a grant.
type PermissionResourceLister interface {
	AllowedResources(ctx context.Context, roles []string, general, action string) (all bool, slugs []string, err error)
}

// RoleOnlyPermissionChecker is the engine's authorization when no plugin has
// registered a rule engine. The kernel ships roles on sys_users and no rule
// store, so this is the ordinary configuration of a build with no rule engine
// registered rather than an error path.
//
// It is the empty rule set, and it answers exactly what a rule store holding
// no rows answers, which is what every install does before its first rule is
// written:
//
//   - super_admin is allowed everything, because only a super_admin can write
//     a rule and a fresh install has none. Refusing it would leave the one
//     role able to grant access as the one being refused.
//   - admin is allowed every schema, the wildcard and a resource of a kind
//     registered with AdminByDefault, because no rule names admin for any
//     of them. An install with no rules still lets its admins manage its
//     content and the plugin's resources. A resource of a kind registered
//     without AdminByDefault, and a name no schema can carry, stay refused.
//   - every other role is refused every action on every resource.
//
// It is deliberately neither of the two easy answers. Allowing everything
// would make a build with no rule engine an open database, and denying
// everything would leave no caller able to write the first rule. It masks no
// field, because a mask only ever comes from a rule, so it does not implement
// FieldMasker and an admin reads every field.
//
// A build in this state says so once at boot. An operator who wants rules
// installs the plugin that owns them.
type RoleOnlyPermissionChecker struct{}

var _ PermissionChecker = RoleOnlyPermissionChecker{}

// Allowed implements PermissionChecker. It reads no table, so it never fails.
func (RoleOnlyPermissionChecker) Allowed(_ context.Context, roles []string, resource, _ string) (bool, error) {
	admitsAdmin := AdminByDefault(resource)
	for _, role := range roles {
		switch role {
		case RoleSuperAdmin:
			return true, nil
		case RoleAdmin:
			if admitsAdmin {
				return true, nil
			}
		}
	}
	return false, nil
}

// AdminByDefault reports whether the admin role may do every action on
// resource while no rule names admin for it: a resource of a kind registered
// with AdminByDefault, a schema name, or the wildcard. A resource of a kind
// is judged by its kind even where it would pass as a schema name, so a kind
// registered without AdminByDefault stays closed to admin. A name that is
// neither, such as a kind's prefix with a slug the kind refuses, is not a
// resource anybody may act on by default. Every PermissionChecker that gives
// admin a default asks this, so the kernel and a rule engine agree on where
// the default holds.
func AdminByDefault(resource string) bool {
	if kind, ok := permissionKindOf(resource); ok {
		return kind.AdminByDefault
	}
	return resource == PermissionResourceAll || schemaNameRe.MatchString(resource)
}
