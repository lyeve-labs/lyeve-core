package api

import (
	"errors"
	"maps"
	"net/http"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/i18n"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// rowScope is the rows of schema the caller reaches for action, whether or
// not a rule grants the action on the type.
func (h *ContentHandler) rowScope(r *http.Request, schema, action string) (core.RowReach, error) {
	reach, err := core.ContentRowScope(r.Context(), h.checker(), h.schemas, requestClaims(r), schema, action)
	// A type nobody defined has no rows, and the store answers its own 404.
	if errors.Is(err, domain.ErrNotFound) {
		return core.RowReach{}, nil
	}
	return reach, err
}

// reachedRow reads the row id of schema for a caller who reaches reach. A row
// outside it is domain.ErrNotFound, the error a missing row gives, so the two
// answer alike. A caller whose reach is narrowed reads past the item cache,
// because the row decides what they may do to it.
func (h *ContentHandler) reachedRow(r *http.Request, schema string, id uuid.UUID, reach core.RowReach) (*domain.Content, error) {
	if reach.All {
		return h.store.GetByID(r.Context(), schema, id)
	}
	item, err := h.store.GetCurrent(r.Context(), schema, id)
	if err != nil {
		return nil, err
	}
	ok, err := h.store.Reaches(r.Context(), reach, item.Data)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, domain.ErrNotFound
	}
	return item, nil
}

// refuseOwner answers 422 naming the owner when a write body carries one for
// a type that keeps it, and reports whether it did. The engine stamps the
// owner, so one a client sends is refused rather than dropped: a client that
// believed it was stored would show the row to the wrong person.
func refuseOwner(w http.ResponseWriter, r *http.Request, sc *domain.Schema, data map[string]any) bool {
	if _, sent := data[core.ContentOwnerKey]; !sent || !sc.WithOwner {
		return false
	}
	respondValidation(w, r, []core.SchemaValidationError{{
		Field: core.ContentOwnerKey,
		Code:  string(i18n.CodeValidationOwnerNotWritable),
		Rule:  "owner",
	}})
	return true
}

// ownerFor is the account a new row of sc belongs to. It answers 403 and
// returns false for a caller who may not create one: a caller below admin
// whose rules reach no row they create, or with no person to own the row on a
// type that keeps an owner.
func (h *ContentHandler) ownerFor(w http.ResponseWriter, r *http.Request, sc *domain.Schema, reach core.RowReach) (uuid.UUID, bool) {
	claims := requestClaims(r)
	person, known := claims.PersonID()
	if !claims.AboveRowScope() && ((sc.WithOwner && !known) || (!reach.All && reach.Owner == uuid.Nil)) {
		httpx.ErrorReq(w, r, http.StatusForbidden, "permission denied")
		return uuid.Nil, false
	}
	return person, true
}

// asWriter returns r for the store writes of this request: a new row is owned
// by owner, and a relation links only to rows the caller reads. It answers
// 503 and returns false when that reach cannot be resolved. It is resolved
// before the write, so no rule is read inside its transaction.
func (h *ContentHandler) asWriter(w http.ResponseWriter, r *http.Request, sc *domain.Schema, owner uuid.UUID) (*http.Request, bool) {
	writer := db.Writer{Owner: owner}
	if !requestClaims(r).AboveRowScope() {
		writer.Bound = true
		writer.Related = map[string]core.RowReach{}
		for _, f := range sc.Fields {
			if _, seen := writer.Related[f.RelationTo]; seen || f.FieldType != "relation" || f.RelationTo == "" {
				continue
			}
			reach, err := h.rowScope(r, f.RelationTo, core.ActionRead)
			if err != nil {
				httpx.StoreError(w, r, err, "database error")
				return nil, false
			}
			writer.Related[f.RelationTo] = reach
		}
	}
	return r.WithContext(db.WithWriter(r.Context(), writer)), true
}

// withoutOwner returns data without the row's owner. A revision holds the one
// the row had, and a restore writes a patch, which carries none.
func withoutOwner(data map[string]any) map[string]any {
	if _, ok := data[core.ContentOwnerKey]; !ok {
		return data
	}
	out := maps.Clone(data)
	delete(out, core.ContentOwnerKey)
	return out
}
