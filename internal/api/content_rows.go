package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/i18n"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// authorizeRows is core.AuthorizeContentRows for the engine's own routes. A
// type nobody defined has no rows, and the store answers its own 404.
func authorizeRows(ctx context.Context, checker core.PermissionChecker, schemas core.SchemaSource, claims *core.AuthClaims, schema, action string) (core.RowReach, error) {
	reach, err := core.AuthorizeContentRows(ctx, checker, schemas, claims, schema, action)
	if errors.Is(err, domain.ErrNotFound) {
		return core.RowReach{}, nil
	}
	return reach, err
}

// refusedType reports whether err is a refusal of the type itself, for a
// reader that answers one by leaving the type out.
func refusedType(err error) bool {
	return errors.Is(err, errSchemaNotAllowed) || errors.Is(err, errScopeDenied) || errors.Is(err, errPermissionDenied)
}

// linkable is the rows of schema a write of the caller may link to, which are
// the ones they read. A type they may not read at all has none.
func (h *ContentHandler) linkable(r *http.Request, schema string) (core.RowReach, error) {
	reach, err := h.authorize(r, schema, core.ActionRead)
	if refusedType(err) {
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

// currentRow is reachedRow read past the item cache for every caller, for one
// that compares the row with what the client holds.
func (h *ContentHandler) currentRow(r *http.Request, schema string, id uuid.UUID, reach core.RowReach) (*domain.Content, error) {
	if reach.All {
		return h.store.GetCurrent(r.Context(), schema, id)
	}
	return h.reachedRow(r, schema, id, reach)
}

// stamp is a column the engine writes on a new row, and how a body that
// carries it is refused.
type stamp struct {
	key  string
	code i18n.Code
	rule string
}

// stampsOf is what the engine stamps on a row of sc: its owner, and the
// organization the owner was in.
func stampsOf(sc *domain.Schema) []stamp {
	var out []stamp
	if sc.WithOwner {
		out = append(out, stamp{core.ContentOwnerKey, i18n.CodeValidationOwnerNotWritable, "owner"})
	}
	if sc.WithOrganization {
		out = append(out, stamp{core.ContentOrgKey, i18n.CodeValidationOrganizationNotWritable, "organization"})
	}
	return out
}

// refuseStamps answers 422 naming the stamp when a write body carries one for
// a type that keeps it, and reports whether it did. One a client sends is
// refused rather than dropped: a client that believed it was stored would show
// the row to the wrong person.
func refuseStamps(w http.ResponseWriter, r *http.Request, sc *domain.Schema, data map[string]any) bool {
	for _, st := range stampsOf(sc) {
		if _, sent := data[st.key]; sent {
			answerStampRefused(w, r, st)
			return true
		}
	}
	return false
}

// dropStamps returns the body of an update without the stamps it carries. A
// client that sends back the row it read names the ones that row has, so the
// same value is dropped and any other is refused as refuseStamps refuses one.
// stored is the row as the caller reads it, so one whose mask hides a stamp is
// refused every value of it and learns nothing from the answer.
func dropStamps(w http.ResponseWriter, r *http.Request, sc *domain.Schema, data, stored map[string]any) (map[string]any, bool) {
	out := data
	for _, st := range stampsOf(sc) {
		sent, named := data[st.key]
		if !named {
			continue
		}
		if !sameID(sent, stored[st.key]) {
			answerStampRefused(w, r, st)
			return nil, false
		}
		out = without(out, st.key)
	}
	return out, true
}

// sameID reports whether a and b are one id, or both none.
func sameID(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	left, errLeft := uuid.Parse(fmt.Sprint(a))
	right, errRight := uuid.Parse(fmt.Sprint(b))
	return errLeft == nil && errRight == nil && left == right
}

func answerStampRefused(w http.ResponseWriter, r *http.Request, st stamp) {
	respondValidation(w, r, []core.SchemaValidationError{{Field: st.key, Code: string(st.code), Rule: st.rule}})
}

// draftForMember returns the body of a new entry with the status a member may
// give it. Publishing is a staff act, so a member's entry of a type with draft
// and publish starts as a draft: the column's own default would publish it.
// A body that asks for any other status is answered 422, null included,
// because a null status reads as published. Any other caller's body is
// returned as it came.
func draftForMember(w http.ResponseWriter, r *http.Request, sc *domain.Schema, data map[string]any) (map[string]any, bool) {
	if !sc.WithDraftPublish || !isMember(r) {
		return data, true
	}
	if status, sent := data[core.ContentStatusKey]; sent && status != core.ContentStatusDraft {
		answerStatusRefused(w, r, i18n.CodeValidationStatusNotWritable)
		return nil, false
	}
	out := make(map[string]any, len(data)+1)
	maps.Copy(out, data)
	out[core.ContentStatusKey] = core.ContentStatusDraft
	return out, true
}

// refuseStatus answers 422 when an update carries a status other than the one
// the entry has, and reports whether it did. An update never writes a status,
// so a client that sends back the entry it read changes nothing, and one that
// asks for another status is told how to change it. sent is the body as it
// came, and stored the entry as the caller reads it, so one whose mask hides
// the status learns nothing from the answer.
func refuseStatus(w http.ResponseWriter, r *http.Request, sc *domain.Schema, sent, stored map[string]any) bool {
	status, named := sent[core.ContentStatusKey]
	if !named || !sc.WithDraftPublish || status == stored[core.ContentStatusKey] {
		return false
	}
	code := i18n.CodeValidationStatusNotUpdatable
	if isMember(r) {
		code = i18n.CodeValidationStatusNotWritable
	}
	answerStatusRefused(w, r, code)
	return true
}

func answerStatusRefused(w http.ResponseWriter, r *http.Request, code i18n.Code) {
	respondValidation(w, r, []core.SchemaValidationError{{
		Field: core.ContentStatusKey,
		Code:  string(code),
		Rule:  "status",
	}})
}

// creatorOf is who a new row of sc is stamped with: the account it belongs to,
// and the organization that account is in. It answers 403 and returns false
// for a caller who may not create one: a caller below admin whose rules reach
// no row they create, or with no person to own the row on a type that keeps an
// owner. It answers 503 when the organization cannot be read, because a row
// stamped with none would be out of its colleagues' reach for good.
func (h *ContentHandler) creatorOf(w http.ResponseWriter, r *http.Request, sc *domain.Schema, reach core.RowReach) (db.Writer, bool) {
	claims := requestClaims(r)
	person, known := claims.PersonID()
	if !claims.AboveRowScope() && ((sc.WithOwner && !known) || (!reach.All && reach.Owner == uuid.Nil && reach.Org == uuid.Nil)) {
		httpx.ErrorReq(w, r, http.StatusForbidden, "permission denied")
		return db.Writer{}, false
	}
	creator := db.Writer{Owner: person}
	if sc.WithOrganization {
		org, err := core.OrganizationOf(r.Context(), claims)
		if err != nil {
			httpx.StoreError(w, r, err, "database error")
			return db.Writer{}, false
		}
		creator.Org = org
	}
	return creator, true
}

// asWriter returns r for the store writes of this request: a new row is
// stamped with what writer names, and a relation links only to rows of targets
// the caller reads. It answers 503 and returns false when that reach cannot be
// resolved. It is resolved before the write, so no rule is read inside its
// transaction, and after every subscriber that may add a link. The store
// refuses a link to a type targets does not name.
func (h *ContentHandler) asWriter(w http.ResponseWriter, r *http.Request, writer db.Writer, targets []string) (*http.Request, bool) {
	if !requestClaims(r).AboveRowScope() {
		writer.Bound = true
		writer.Related = map[string]core.RowReach{}
		for _, target := range targets {
			if _, seen := writer.Related[target]; seen {
				continue
			}
			reach, err := h.linkable(r, target)
			if err != nil {
				httpx.StoreError(w, r, err, "database error")
				return nil, false
			}
			writer.Related[target] = reach
		}
	}
	return r.WithContext(db.WithWriter(r.Context(), writer)), true
}

// linkTargets names the types a write of rows to sc links to: the target of
// every relation a row carries a value for, under the field's own name or its
// column's, and of every one a new row takes a default for.
func linkTargets(sc *domain.Schema, rows ...map[string]any) []string {
	var out []string
	for _, f := range sc.Fields {
		if f.FieldType != "relation" || f.RelationTo == "" || slices.Contains(out, f.RelationTo) {
			continue
		}
		if f.Default != nil || slices.ContainsFunc(rows, func(row map[string]any) bool {
			_, named := row[f.Name]
			_, keyed := row[core.FKColumn(f.Name, f.RelationFKName)]
			return named || keyed
		}) {
			out = append(out, f.RelationTo)
		}
	}
	return out
}

// withoutStamps returns data without the row's owner and organization. A
// revision holds the ones the row had, and a restore writes a patch, which
// carries neither.
func withoutStamps(data map[string]any) map[string]any {
	return without(without(data, core.ContentOwnerKey), core.ContentOrgKey)
}

// without returns data without key, and never edits the map it is given.
func without(data map[string]any, key string) map[string]any {
	if _, ok := data[key]; !ok {
		return data
	}
	out := maps.Clone(data)
	delete(out, key)
	return out
}
