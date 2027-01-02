package core

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
)

// The refusals AuthorizeContent reports. Anything else it returns is the rule
// store failing, which a transport answers as unavailable rather than as a
// refusal.
var (
	ErrNoCaller         = errors.New("no caller")
	ErrSchemaNotAllowed = errors.New("content type not allowed for this credential")
	ErrScopeDenied      = errors.New("insufficient scope")
	ErrPermissionDenied = errors.New("permission denied")
	// ErrHiddenFieldQueried is a filter or a sort that names a field the
	// caller's mask hides.
	ErrHiddenFieldQueried = errors.New("a filter or sort names a field this caller cannot read")
)

// PermissionCheckerOf returns the checker v provides, read at the moment of
// the call. Anything that does not provide one gets the kernel's role-only
// checker, so a transport that cannot reach the rules is closed rather than
// open.
func PermissionCheckerOf(v any) PermissionChecker {
	if p, ok := v.(PermissionCheckerProvider); ok {
		if c := p.PermissionChecker(); c != nil {
			return c
		}
	}
	return RoleOnlyPermissionChecker{}
}

// AuthorizeContent is the one decision every content transport makes before
// it reads or writes an entry of schema. A caller limited to a list of
// schemas is refused one outside it, an API key whose scopes do not grant
// action on schema is refused next, and then the caller's roles go through
// checker for action. With no rule naming it, an admin is allowed every
// action on every schema, and a rule naming admin on the schema or on "*"
// decides from then on. A role other than admin and super_admin needs a rule.
//
// The scope is asked here and not only at the route. A route's scope gate
// reads the schema its path names. A relation, a populated field and a
// transport that serves every schema from one endpoint each reach a schema
// no gate saw, so a key held to content.posts would read authors through
// posts. The terms are the gate's: content:<action> covers every schema,
// content.<schema>:<action> covers that one, and a key holding admin or
// super_admin answers to its role instead of its scopes. A caller that is
// not an API key is judged by its roles alone.
//
// A member of a built site is refused a type their site does not list, before
// any rule is asked. See MemberTypeSource.
//
// Nil claims are refused. Every content transport authenticates first, so a
// missing caller means a route mounted without authentication, and a gate
// that waves through what it cannot identify is open to everyone.
//
// It answers for the whole type, so a caller whose rules narrow the type to
// some of its rows is refused: a transport that asks only this would serve
// the rest of them too. A checker with no RowScoper cannot say which rows,
// so it is refused a type whose rows are private, and a definition that
// cannot be read is an error. A transport that holds each row to the caller's
// reach asks AuthorizeContentRows instead.
func AuthorizeContent(ctx context.Context, checker PermissionChecker, claims *AuthClaims, schema, action string) error {
	if err := authorizeContentType(ctx, checker, claims, schema, action); err != nil {
		return err
	}
	if claims.AboveRowScope() {
		return nil
	}
	whole, err := reachesWholeType(ctx, checker, claims, schema, action)
	if err != nil {
		return fmt.Errorf("row scope %s: %w", schema, err)
	}
	if !whole {
		return ErrPermissionDenied
	}
	return nil
}

// reachesWholeType reports whether checker's rules give the caller every row
// of schema. The caller hands no definition, so a checker that knows nothing
// of rows is judged by the ones registered for the process.
func reachesWholeType(ctx context.Context, checker PermissionChecker, claims *AuthClaims, schema, action string) (bool, error) {
	if scoper, ok := checker.(RowScoper); ok {
		scope, err := scoper.RowScope(ctx, claims, schema, action)
		return scope.All, err
	}
	private, err := typeKeepsPrivateRows(ctx, schema)
	return !private, err
}

// authorizeContentType decides the action on the type alone.
func authorizeContentType(ctx context.Context, checker PermissionChecker, claims *AuthClaims, schema, action string) error {
	if claims == nil {
		return ErrNoCaller
	}
	if !claims.AllowsSchema(schema) {
		return ErrSchemaNotAllowed
	}
	if claims.MemberSite != "" {
		listed, err := siteOpensType(ctx, claims, schema)
		if err != nil {
			return err
		}
		if !listed {
			return ErrSchemaNotAllowed
		}
	}
	if claims.IsAPIKey && !claims.HasRole(RoleAdmin) && !claims.HasRole(RoleSuperAdmin) &&
		!ScopeGrants(claims.Scopes, "content."+schema, action) {
		return ErrScopeDenied
	}
	if checker == nil {
		checker = RoleOnlyPermissionChecker{}
	}
	allowed, err := checker.Allowed(ctx, claims.Roles, schema, action)
	if err != nil {
		return fmt.Errorf("permission check %s: %w", schema, err)
	}
	if !allowed {
		return ErrPermissionDenied
	}
	return nil
}

// HiddenFields is the set of fields of one schema a caller may not read.
type HiddenFields map[string]struct{}

// Names reports whether key names a hidden field: the field itself, or the
// column a relation field is stored and filtered in, which carries an _id
// suffix. A filter or a sort on a hidden field answers which entries hold a
// guessed value, so it reads the field as surely as serving it would. A
// column whose name the relation's definition overrides is named once the set
// has been through WithRelations.
func (h HiddenFields) Names(key string) bool {
	if len(h) == 0 {
		return false
	}
	if _, ok := h[key]; ok {
		return true
	}
	if base, ok := strings.CutSuffix(key, "_id"); ok {
		_, hidden := h[base]
		return hidden
	}
	return false
}

// Apply returns data without the hidden fields. It drops exactly the keys
// Names reports, so a response never carries a field that a filter on it is
// refused for. It copies an entry it changes and never edits the map it is
// given.
func (h HiddenFields) Apply(data map[string]any) map[string]any {
	if len(h) == 0 || len(data) == 0 {
		return data
	}
	out := make(map[string]any, len(data))
	for k, v := range data {
		if !h.Names(k) {
			out[k] = v
		}
	}
	return out
}

// WithRelations returns the set with both forms of each belongs_to relation
// in fields hidden together. Such a relation reaches a reader as the column
// it is stored in, and as the related record under the field name when it is
// populated. A rule may name either form, and a set that hides one while
// serving the other serves the relation. Reading the schema's own fields
// finds a column whose name the definition overrides as well. The set it is
// called on is not changed.
func (h HiddenFields) WithRelations(fields []SchemaField) HiddenFields {
	if len(h) == 0 {
		return h
	}
	out := maps.Clone(h)
	for _, f := range fields {
		if f.FieldType != "relation" || (f.RelationType != RelBelongsTo && f.RelationType != "") {
			continue
		}
		col := FKColumn(f.Name, f.RelationFKName)
		_, byName := h[f.Name]
		_, byColumn := h[col]
		if byName || byColumn {
			out[f.Name] = struct{}{}
			out[col] = struct{}{}
		}
	}
	return out
}

// ContentHiddenFields resolves the fields of schema the caller may not read.
// A checker that does not implement FieldMasker hides nothing, since a mask
// only ever comes from a rule. Resolve it once per request, because each
// resolution asks the rule store once per role. A transport that holds the
// schema's definition passes the set through WithRelations, so a relation's
// column and its populated record are hidden together.
func ContentHiddenFields(ctx context.Context, checker PermissionChecker, claims *AuthClaims, schema string) (HiddenFields, error) {
	masker, ok := checker.(FieldMasker)
	if !ok {
		return nil, nil
	}
	if claims == nil {
		return nil, ErrNoCaller
	}
	fields, err := masker.FieldMask(ctx, claims.Roles, schema)
	if err != nil {
		return nil, fmt.Errorf("field mask %s: %w", schema, err)
	}
	if len(fields) == 0 {
		return nil, nil
	}
	hidden := make(HiddenFields, len(fields))
	for _, f := range fields {
		hidden[f] = struct{}{}
	}
	return hidden, nil
}

// ContentFieldMask is ContentHiddenFields as the function that drops the
// hidden fields from an entry.
func ContentFieldMask(ctx context.Context, checker PermissionChecker, claims *AuthClaims, schema string) (func(map[string]any) map[string]any, error) {
	hidden, err := ContentHiddenFields(ctx, checker, claims, schema)
	if err != nil {
		return nil, err
	}
	return hidden.Apply, nil
}
