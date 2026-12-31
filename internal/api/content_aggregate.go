package api

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// Aggregate counts the entries List serves the caller for the same filters,
// as a whole and, with ?group_by=field, for each value of that field.
// GET /api/v1/content/{schema}/aggregate
//
// A count says what a list would, so every check on a list is made here, and
// the pre-request hook is told of a list.
func (h *ContentHandler) Aggregate(w http.ResponseWriter, r *http.Request) {
	schemaName := chi.URLParam(r, "schema")
	if !h.runBeforeRequest(w, r, schemaName, "list") {
		return
	}
	reach, ok := h.checkPermission(w, r, schemaName, core.ActionRead)
	if !ok {
		return
	}
	filters, ranges, conds, ok := listFilters(w, r)
	if !ok {
		return
	}
	columns := queriedColumns(filters, ranges, conds, db.ListSort{})
	groupBy := ""
	if vals, sent := r.URL.Query()["group_by"]; sent {
		if len(vals) != 1 || vals[0] == "" {
			httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid query parameter: group_by")
			return
		}
		groupBy = vals[0]
		columns = append(columns, groupBy)
	}
	if !h.refuseHiddenFilters(w, r, schemaName, columns) || !h.checkStatusFilter(w, r, schemaName, filters) {
		return
	}
	h.draftResponse(w, r, schemaName)

	out, err := h.store.Aggregate(r.Context(), schemaName, db.ListQuery{
		Filters: filters, Ranges: ranges, Conditions: conds, PathGate: h.pathGate(w, r, h.relatedGate(r, schemaName)), Rows: reach,
	}, groupBy)
	if errors.Is(err, db.ErrNotGroupable) {
		httpx.ErrorReq(w, r, http.StatusUnprocessableEntity,
			"group_by takes a text field with options, a boolean field or a belongs_to relation")
		return
	}
	if err != nil {
		storeError(w, r, err, "failed to count content")
		return
	}
	respond(w, http.StatusOK, out)
}
