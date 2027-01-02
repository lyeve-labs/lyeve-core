package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// ContentOwnerKey is the column a content type with WithOwner keeps its row's
// owner in, and the key a content row and a content event's payload carry it
// under. It holds an account id, or null for a row written with no person
// behind it. The engine writes it and no request body may.
const ContentOwnerKey = "_owner"

// RowScope is the answer of a RowScoper: which rows of one content type a
// caller reaches for one action. The rows are the union of what each field
// names, and the zero value reaches none.
type RowScope struct {
	// All is every row the tenant holds.
	All bool
	// Own is the rows the caller owns. It reaches nothing for a caller with
	// no person behind it, an API key included.
	Own bool
	// Org is the rows of the caller's organization, on a type that keeps one.
	// It reaches nothing for a caller in no organization or with no person
	// behind it, an API key included.
	Org bool
	// Parent names a belongs_to field of the type. It adds the rows whose
	// parent the caller reaches for reading, one level up: a parent type
	// whose own scope names a Parent adds nothing by it. A type is read
	// through one parent, so a rule on a type with several belongs_to fields
	// names the one that carries access. Only a read follows it. Any other
	// action is decided by All, Own and Org.
	Parent string
}

// RowScoper narrows a content type to some of its rows. It is optional on a
// PermissionChecker, like FieldMasker, and the plugin that owns the rules
// implements it. It is asked after Allowed has granted action on schema, for
// every caller below admin.
//
// Public delivery asks it too, for reading, with claims that name no role and
// no person. It serves a type only when the answer is All, so a type no rule
// narrows answers All there as well. It asks once for each type an anonymous
// request reads, so an implementation answers claims that name no person
// without a membership read. Otherwise every anonymous page view costs one
// per type.
//
// For a person the answer is read on every request, so a rule that reads a
// membership reads it here and never from a claim. The error is a store
// failure and nothing else, and the request that met it is answered 503.
type RowScoper interface {
	RowScope(ctx context.Context, claims *AuthClaims, schema, action string) (RowScope, error)
}

// RowReach is a RowScope resolved for one caller, in the terms a query needs.
// The zero value reaches no row, so a reader that never resolved one serves
// nothing.
type RowReach struct {
	// All is every row, and the other fields then say nothing.
	All bool
	// Owner is the account whose rows are reached, or uuid.Nil for none.
	Owner uuid.UUID
	// Org is the organization whose rows are reached, or uuid.Nil for none. A
	// reader that knows nothing of it reaches fewer rows and never more.
	Org uuid.UUID
	// Parent is the rows reached through their parent, or nil for none. It is
	// one level deep and one parent wide, as RowScope.Parent is.
	Parent *ParentReach
}

// ParentReach is the rows of a type whose parent row is reached.
type ParentReach struct {
	// Schema is the parent type, and Column the column of the child that
	// holds the parent's id.
	Schema string
	Column string
	// SoftDelete says the parent type keeps deleted rows, which reach nothing.
	SoftDelete bool
	// All is every parent row. Owner is the account whose parent rows count,
	// and Org the organization whose parent rows do.
	All   bool
	Owner uuid.UUID
	Org   uuid.UUID
}

// PersonID returns the account behind the caller, and false when there is
// none: nil claims, an API key, whose UserID is the key's own id, or a
// subject that is no account id. An admin token acts for its owner.
func (c *AuthClaims) PersonID() (uuid.UUID, bool) {
	if c == nil || c.IsAPIKey || c.APIKeyID != "" {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(c.UserID)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, false
	}
	return id, true
}

// AboveRowScope reports whether no row rule binds the caller. Admin and super
// admin reach every row of the tenant.
func (c *AuthClaims) AboveRowScope() bool {
	return c.HasRole(RoleAdmin) || c.HasRole(RoleSuperAdmin)
}

// AuthorizeContentRows is AuthorizeContent for a transport that holds each
// row to the caller's reach: it decides the action on the type, and answers
// the rows of it the caller reaches.
func AuthorizeContentRows(ctx context.Context, checker PermissionChecker, schemas SchemaSource, claims *AuthClaims, schema, action string) (RowReach, error) {
	if err := authorizeContentType(ctx, checker, claims, schema, action); err != nil {
		return RowReach{}, err
	}
	return ContentRowScope(ctx, checker, schemas, claims, schema, action)
}

// ContentRowScope resolves the rows of schema the caller reaches for action.
// It does not decide whether the caller may act on the type at all, which
// AuthorizeContentRows does first.
//
// It fails closed. A checker that does not implement RowScoper reaches every
// row of a type with no private rows, and none of any other, because rules
// that cannot be asked about rows cannot vouch for them. A definition or a
// rule that cannot be read is an error, and a type the source does not know
// reaches nothing.
func ContentRowScope(ctx context.Context, checker PermissionChecker, schemas SchemaSource, claims *AuthClaims, schema, action string) (RowReach, error) {
	if claims == nil {
		return RowReach{}, ErrNoCaller
	}
	if claims.AboveRowScope() {
		return RowReach{All: true}, nil
	}
	sc, scope, err := rowScopeOf(ctx, checker, schemas, claims, schema, action)
	if err != nil || sc == nil {
		return RowReach{}, err
	}
	org, err := orgReached(ctx, sc, scope, claims)
	if err != nil {
		return RowReach{}, err
	}
	reach := RowReach{All: scope.All, Owner: ownerReached(sc, scope, claims), Org: org}
	if reach.All || scope.Parent == "" || action != ActionRead {
		return reach, nil
	}
	for _, f := range sc.Fields {
		if f.Name != scope.Parent || f.FieldType != "relation" || (f.RelationType != RelBelongsTo && f.RelationType != "") {
			continue
		}
		// A parent type the caller may not read at all shows none of its rows,
		// so it shows none of theirs either.
		switch err := authorizeContentType(ctx, checker, claims, f.RelationTo, action); {
		case errors.Is(err, ErrSchemaNotAllowed), errors.Is(err, ErrScopeDenied), errors.Is(err, ErrPermissionDenied):
			return reach, nil
		case err != nil:
			return RowReach{}, err
		}
		parent, parentScope, err := rowScopeOf(ctx, checker, schemas, claims, f.RelationTo, action)
		if err != nil {
			return RowReach{}, err
		}
		if parent == nil {
			return reach, nil
		}
		parentOrg, err := orgReached(ctx, parent, parentScope, claims)
		if err != nil {
			return RowReach{}, err
		}
		through := ParentReach{
			Schema: parent.Name, Column: FKColumn(f.Name, f.RelationFKName), SoftDelete: parent.WithSoftDelete,
			All: parentScope.All, Owner: ownerReached(parent, parentScope, claims), Org: parentOrg,
		}
		if through.All || through.Owner != uuid.Nil || through.Org != uuid.Nil {
			reach.Parent = &through
		}
	}
	return reach, nil
}

// rowScopeOf answers the definition of schema and the scope the checker gives
// the caller on it. The definition is nil for a type the source does not know.
func rowScopeOf(ctx context.Context, checker PermissionChecker, schemas SchemaSource, claims *AuthClaims, schema, action string) (*Schema, RowScope, error) {
	if schemas == nil {
		return nil, RowScope{}, nil
	}
	sc, err := schemas.GetByName(ctx, schema)
	if unknownType(err) || (err == nil && sc == nil) {
		return nil, RowScope{}, nil
	}
	if err != nil {
		return nil, RowScope{}, fmt.Errorf("row scope %s: %w", schema, err)
	}
	scoper, ok := checker.(RowScoper)
	if !ok {
		return sc, RowScope{All: !sc.KeepsPrivateRows()}, nil
	}
	scope, err := scoper.RowScope(ctx, claims, schema, action)
	if err != nil {
		return nil, RowScope{}, fmt.Errorf("row scope %s: %w", schema, err)
	}
	return sc, scope, nil
}

// unknownType reports whether err is a definition lookup answering that no
// such type exists. An engine that keeps its definitions in a table answers
// ErrNotFound for one, as it does for any other row.
func unknownType(err error) bool {
	return errors.Is(err, ErrSchemaNotFound) || errors.Is(err, ErrNotFound)
}

// ownerReached is the account whose rows of sc scope reaches. A type with no
// owner column has no owned row.
func ownerReached(sc *Schema, scope RowScope, claims *AuthClaims) uuid.UUID {
	if !scope.Own || !sc.WithOwner {
		return uuid.Nil
	}
	person, _ := claims.PersonID()
	return person
}

// orgReached is the organization whose rows of sc scope reaches. It asks for
// the caller's only when the answer decides something, and a source that
// cannot answer is an error.
func orgReached(ctx context.Context, sc *Schema, scope RowScope, claims *AuthClaims) (uuid.UUID, error) {
	if scope.All || !scope.Org || !sc.WithOrganization {
		return uuid.Nil, nil
	}
	org, err := OrganizationOf(ctx, claims)
	if err != nil {
		return uuid.Nil, fmt.Errorf("row scope %s: %w", sc.Name, err)
	}
	return org, nil
}
