package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	apimw "github.com/lyeve-labs/lyeve-core/internal/middleware"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
	"github.com/lyeve-labs/lyeve-core/pkg/reqparse"
)

// List returns content entries for a schema with optional filters, pagination, and population.
// GET /api/v1/content/{schema}
func (h *ContentHandler) List(w http.ResponseWriter, r *http.Request) {
	schemaName := chi.URLParam(r, "schema")
	if !h.runBeforeRequest(w, r, schemaName, "list") {
		return
	}
	reach, ok := h.checkPermission(w, r, schemaName, "read")
	if !ok {
		return
	}
	hidden, maskOK := h.hiddenFor(w, r, schemaName)
	if !maskOK {
		return
	}
	mask := hidden.Apply
	fields, ok := h.readFields(w, r, schemaName, hidden)
	if !ok {
		return
	}

	limit, err := reqparse.QueryInt(r, "limit", contentListDefaultLimit)
	if err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid query parameter: limit")
		return
	}
	limit = clampLimit(limit, contentListMinLimit, contentListMaxLimit)
	offset, err := reqparse.QueryOffset(r)
	if err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid query parameter: offset")
		return
	}

	filters, ranges, conds, ok := listFilters(w, r)
	if !ok {
		return
	}
	sort, ok := parseListSort(r)
	if !ok {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid query parameter: sort")
		return
	}
	if !h.refuseHiddenFilters(w, r, schemaName, queriedColumns(filters, ranges, conds, sort)) {
		return
	}
	loc, locale, ok := h.readLocale(w, r)
	if !ok {
		return
	}

	if !h.checkStatusFilter(w, r, schemaName, filters) {
		return
	}
	h.draftResponse(w, r, schemaName)

	related := h.relatedGate(r, schemaName)
	items, err := h.store.ListPage(r.Context(), schemaName, db.ListQuery{
		Limit: limit, Offset: offset, Filters: filters, Ranges: ranges, Conditions: conds, Sort: sort,
		PathGate: h.pathGate(w, r, related), Rows: reach,
	})
	if err != nil {
		storeError(w, r, err, "failed to list content")
		return
	}

	// ?populate=author,tags&depth=2: resolve related records inline
	if !h.populate(w, r, items, hidden, related) {
		return
	}

	if !h.localizeAll(w, r, loc, locale, schemaName, items) {
		return
	}
	for _, item := range items {
		item.Data = mask(item.Data)
		h.runAfterResponse(r, schemaName, "list", item.Data)
		item.Data = fields.apply(item.Data)
	}

	respond(w, http.StatusOK, items)
}

// Get returns a single content entry by ID.
// GET /api/v1/content/{schema}/{id}
func (h *ContentHandler) Get(w http.ResponseWriter, r *http.Request) {
	schemaName := chi.URLParam(r, "schema")
	if !h.runBeforeRequest(w, r, schemaName, "get") {
		return
	}
	reach, ok := h.checkPermission(w, r, schemaName, "read")
	if !ok {
		return
	}
	hidden, maskOK := h.hiddenFor(w, r, schemaName)
	if !maskOK {
		return
	}
	mask := hidden.Apply
	fields, ok := h.readFields(w, r, schemaName, hidden)
	if !ok {
		return
	}

	id, err := reqparse.ParseUUID(r, "id")
	if err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid id")
		return
	}
	loc, locale, ok := h.readLocale(w, r)
	if !ok {
		return
	}

	item, err := h.reachedRow(r, schemaName, id, reach)
	if err != nil {
		storeError(w, r, err, "failed to get content")
		return
	}
	// The list leaves unpublished rows out, and a read by id has to agree,
	// or an id learned from a webhook, a log or a guess reads a draft. The
	// answer is the one a missing row gets, so the read does not confirm
	// that the draft exists.
	if drafts := h.draftResponse(w, r, schemaName); !drafts && !isPublished(item.Data) {
		httpx.ErrorReq(w, r, http.StatusNotFound, "not found")
		return
	}

	if !h.populate(w, r, []*domain.Content{item}, hidden, h.relatedGate(r, schemaName)) {
		return
	}

	if !h.localize(w, r, loc, locale, item) {
		return
	}
	h.runAfterResponse(r, schemaName, "get", item.Data)
	item.Data = fields.apply(mask(item.Data))
	respond(w, http.StatusOK, item)
}

// Create inserts a new content entry.
// POST /api/v1/content/{schema}
// Body: {"data": {...}}
func (h *ContentHandler) Create(w http.ResponseWriter, r *http.Request) {
	schemaName := chi.URLParam(r, "schema")
	if !h.runBeforeRequest(w, r, schemaName, "create") {
		return
	}
	reach, ok := h.checkPermission(w, r, schemaName, "create")
	if !ok {
		return
	}
	mask, maskOK := h.maskFor(w, r, schemaName)
	if !maskOK {
		return
	}

	var input struct {
		Data map[string]any `json:"data"`
	}
	sc, scErr := h.writeSchema(r, schemaName)
	if err := decodeContentBody(r.Body, sc, &input); err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid JSON")
		return
	}
	if scErr != nil {
		storeError(w, r, scErr, "failed to load content type for validation")
		return
	}
	if refuseNoData(w, r, input.Data) {
		return
	}
	if err := coerceNumbers(sc, input.Data); err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid JSON")
		return
	}

	creator, ok := h.creatorOf(w, r, sc, reach)
	if !ok || refuseStamps(w, r, sc, input.Data) {
		return
	}
	data, ok := draftForMember(w, r, sc, input.Data)
	if !ok {
		return
	}
	data, ok = h.prepareCreate(w, r, sc, data)
	if !ok {
		return
	}
	input.Data = data

	if err := h.hooks.Run(r.Context(), hooks.Event{
		Type: hooks.BeforeCreate, Schema: schemaName, Data: input.Data,
	}); err != nil {
		httpx.ErrorReq(w, r, http.StatusUnprocessableEntity, "blocked by pre-create hook")
		return
	}

	stored, ok := h.asWriter(w, r, creator, linkTargets(sc, input.Data))
	if !ok {
		return
	}
	item, err := h.store.Insert(stored.Context(), schemaName, input.Data)
	if err != nil {
		storeError(w, r, err, "failed to create content")
		return
	}

	h.publishAfter(r, core.AfterCreate, schemaName, item.ID.String(), nil, item.Data)

	h.runAfterResponse(r, schemaName, "create", item.Data)
	item.Data = mask(item.Data)
	respond(w, http.StatusCreated, item)
}

// Update writes the fields the body carries to an existing content entry and
// leaves every other field as it is stored.
// PUT /api/v1/content/{schema}/{id}
// Body: {"data": {...}}
func (h *ContentHandler) Update(w http.ResponseWriter, r *http.Request) {
	schemaName := chi.URLParam(r, "schema")
	if !h.runBeforeRequest(w, r, schemaName, "update") {
		return
	}
	reach, ok := h.checkPermission(w, r, schemaName, "update")
	if !ok {
		return
	}
	mask, maskOK := h.maskFor(w, r, schemaName)
	if !maskOK {
		return
	}

	id, err := reqparse.ParseUUID(r, "id")
	if err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid id")
		return
	}

	var input struct {
		Data map[string]any `json:"data"`
	}
	sc, scErr := h.writeSchema(r, schemaName)
	if err := decodeContentBody(r.Body, sc, &input); err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid JSON")
		return
	}
	if scErr != nil {
		storeError(w, r, scErr, "failed to load content type for validation")
		return
	}
	if refuseNoData(w, r, input.Data) {
		return
	}
	sent := input.Data
	input.Data = withoutStatus(sent)
	if err := coerceNumbers(sc, input.Data); err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid JSON")
		return
	}

	// A status in the body is compared with the entry's, and the item cache can
	// hold the one another replica has since changed.
	read := h.reachedRow
	if _, named := sent[core.ContentStatusKey]; named {
		read = h.currentRow
	}
	existing, err := read(r, schemaName, id, reach)
	if err != nil {
		storeError(w, r, err, "failed to get content for update")
		return
	}

	// The stamps and the status are judged after the row, so a body that
	// carries one says nothing about a row the caller does not reach.
	input.Data, ok = dropStamps(w, r, sc, input.Data, mask(existing.Data))
	if !ok {
		return
	}

	item, existing, err := h.saveRacing(r, schemaName, id, existing, reach, func(current *domain.Content) (*domain.Content, error) {
		if refuseStatus(w, r, sc, sent, mask(current.Data)) {
			return nil, errAnswered
		}
		if !h.validatePatch(w, r, sc, input.Data, current.Data) {
			return nil, errAnswered
		}

		if err := h.hooks.Run(r.Context(), hooks.Event{
			Type: hooks.BeforeUpdate, Schema: schemaName, Data: input.Data, OldData: current.Data,
		}); err != nil {
			httpx.ErrorReq(w, r, http.StatusUnprocessableEntity, "blocked by pre-update hook")
			return nil, errAnswered
		}
		stored, ok := h.asWriter(w, r, db.Writer{}, linkTargets(sc, input.Data))
		if !ok {
			return nil, errAnswered
		}

		// Snapshot the pre-update state so the revision history records every
		// write and the restore path has something to restore.
		h.snapshot(r, schemaName, id, current.Data)

		return h.store.Update(stored.Context(), schemaName, id, input.Data, current.UpdatedAt)
	})
	if errors.Is(err, errAnswered) {
		return
	}
	if err != nil {
		storeError(w, r, err, "failed to update content")
		return
	}

	h.publishAfter(r, core.AfterUpdate, schemaName, id.String(), existing.Data, item.Data)

	h.runAfterResponse(r, schemaName, "update", item.Data)
	item.Data = mask(item.Data)
	respond(w, http.StatusOK, item)
}

// refuseNoData answers 400 when a write body holds no data object, and reports
// whether it did. The decoder passes over a key it does not know, so fields
// sent beside data and not in it would be lost under a success. An empty
// object is an entry with no values, and is stored.
func refuseNoData(w http.ResponseWriter, r *http.Request, data map[string]any) bool {
	if data != nil {
		return false
	}
	httpx.ErrorReq(w, r, http.StatusBadRequest, "the request body must carry the entry's fields in a data object")
	return true
}

// errAnswered is what a save passed to saveRacing returns once it has
// answered the request itself.
var errAnswered = errors.New("content: request answered")

// saveRacing runs save against existing, the entry as the handler read it.
// The API carries no version for an entry, so a write that lands between that
// read and the save's update is one the caller never judged. A save that
// loses that race reads the entry again from the database, because the cache
// can still hold the row the race replaced, and runs once more, so the later
// writer wins. A second loss comes back as db.ErrContentConflict, which
// answers 409. It returns the entry the last attempt saved against. An entry
// read again is held to reach once more.
//
// No connection is held across the attempts: each store call takes and
// returns its own, and no transaction is open between them. Each wait for a
// connection keeps the request's bound, and once the pool refused a request
// every later wait in it fails at once, so a busy pool never reaches the
// retry.
func (h *ContentHandler) saveRacing(r *http.Request, schemaName string, id uuid.UUID, existing *domain.Content, reach core.RowReach, save func(existing *domain.Content) (*domain.Content, error)) (*domain.Content, *domain.Content, error) {
	item, err := save(existing)
	if !errors.Is(err, db.ErrContentConflict) {
		return item, existing, err
	}
	existing, err = h.currentRow(r, schemaName, id, reach)
	if err != nil {
		return nil, nil, err
	}
	item, err = save(existing)
	return item, existing, err
}

// Delete removes a content entry.
// DELETE /api/v1/content/{schema}/{id}
func (h *ContentHandler) Delete(w http.ResponseWriter, r *http.Request) {
	schemaName := chi.URLParam(r, "schema")
	if !h.runBeforeRequest(w, r, schemaName, "delete") {
		return
	}
	reach, ok := h.checkPermission(w, r, schemaName, "delete")
	if !ok {
		return
	}

	id, err := reqparse.ParseUUID(r, "id")
	if err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid id")
		return
	}

	existing, err := h.reachedRow(r, schemaName, id, reach)
	if err != nil {
		storeError(w, r, err, "failed to get content for delete")
		return
	}

	if err := h.hooks.Run(r.Context(), hooks.Event{
		Type: hooks.BeforeDelete, Schema: schemaName, Data: existing.Data,
	}); err != nil {
		httpx.ErrorReq(w, r, http.StatusUnprocessableEntity, "blocked by pre-delete hook")
		return
	}

	if err := h.store.Delete(r.Context(), schemaName, id); err != nil {
		storeError(w, r, err, "failed to delete content")
		return
	}

	h.publishAfter(r, core.AfterDelete, schemaName, id.String(), existing.Data, nil)

	w.WriteHeader(http.StatusNoContent)
}

// BulkCreate inserts multiple records in a single transaction.
// POST /api/v1/content/{schema}/bulk
// Body: {"items": [{...}, ...]}
func (h *ContentHandler) BulkCreate(w http.ResponseWriter, r *http.Request) {
	schemaName := chi.URLParam(r, "schema")
	if !h.runBeforeRequest(w, r, schemaName, "create") {
		return
	}
	reach, ok := h.checkPermission(w, r, schemaName, "create")
	if !ok {
		return
	}
	mask, maskOK := h.maskFor(w, r, schemaName)
	if !maskOK {
		return
	}

	var body struct {
		Items []map[string]any `json:"items"`
	}
	sc, scErr := h.writeSchema(r, schemaName)
	if err := decodeContentBody(r.Body, sc, &body); err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid JSON")
		return
	}
	if len(body.Items) == 0 {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "items must not be empty")
		return
	}
	if len(body.Items) > bulkCreateMaxItems {
		httpx.ErrorReq(w, r, http.StatusBadRequest, fmt.Sprintf("bulk insert limited to %d items per request", bulkCreateMaxItems))
		return
	}
	if scErr != nil {
		storeError(w, r, scErr, "failed to load content type for validation")
		return
	}

	for _, item := range body.Items {
		if item == nil {
			httpx.ErrorReq(w, r, http.StatusBadRequest, "each item must be an object holding the entry's fields")
			return
		}
		if err := coerceNumbers(sc, item); err != nil {
			httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid JSON")
			return
		}
	}
	creator, ok := h.creatorOf(w, r, sc, reach)
	if !ok {
		return
	}
	for _, item := range body.Items {
		if refuseStamps(w, r, sc, item) {
			return
		}
	}
	for i, item := range body.Items {
		data, ok := h.prepareCreate(w, r, sc, item)
		if !ok {
			return
		}
		body.Items[i] = data
	}

	// Run BeforeCreate hook for each item
	for _, item := range body.Items {
		if err := h.hooks.Run(r.Context(), hooks.Event{
			Type: hooks.BeforeCreate, Schema: schemaName, Data: item,
		}); err != nil {
			httpx.ErrorReq(w, r, http.StatusUnprocessableEntity, "blocked by pre-create hook")
			return
		}
	}

	stored, ok := h.asWriter(w, r, creator, linkTargets(sc, body.Items...))
	if !ok {
		return
	}
	results, err := h.store.BulkInsert(stored.Context(), schemaName, body.Items)
	if err != nil {
		if !storeRefused(w, r, err) {
			httpx.ErrorReq(w, r, storeFailureStatus(r, err), "bulk insert failed")
		}
		return
	}

	for _, item := range results {
		h.publishAfter(r, core.AfterCreate, schemaName, item.ID.String(), nil, item.Data)
		h.runAfterResponse(r, schemaName, "create", item.Data)
		item.Data = mask(item.Data)
	}

	respond(w, http.StatusCreated, results)
}

// ListCursor returns records using cursor-based (keyset) pagination.
// GET /api/v1/content/{schema}/cursor
func (h *ContentHandler) ListCursor(w http.ResponseWriter, r *http.Request) {
	schemaName := chi.URLParam(r, "schema")
	if !h.runBeforeRequest(w, r, schemaName, "list") {
		return
	}
	reach, ok := h.checkPermission(w, r, schemaName, "read")
	if !ok {
		return
	}
	hidden, maskOK := h.hiddenFor(w, r, schemaName)
	if !maskOK {
		return
	}
	mask := hidden.Apply
	fields, ok := h.readFields(w, r, schemaName, hidden)
	if !ok {
		return
	}

	cursor := r.URL.Query().Get("cursor")
	limit, err := reqparse.QueryInt(r, "limit", 20)
	if err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid query parameter: limit")
		return
	}
	limit = clampLimit(limit, contentListMinLimit, contentListMaxLimit)
	sort, ok := parseListSort(r)
	if !ok {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid query parameter: sort")
		return
	}
	if !h.refuseHiddenFilters(w, r, schemaName, queriedColumns(nil, nil, nil, sort)) {
		return
	}
	loc, locale, ok := h.readLocale(w, r)
	if !ok {
		return
	}

	items, err := h.store.ListCursorSorted(r.Context(), schemaName, cursor, limit, h.draftResponse(w, r, schemaName), sort, reach)
	if err != nil {
		storeError(w, r, err, "failed to list content")
		return
	}

	// ?populate=author,tags&depth=2: resolve related records inline
	if !h.populate(w, r, items, hidden, h.relatedGate(r, schemaName)) {
		return
	}

	var nextCursor string
	if len(items) == limit && len(items) > 0 {
		nextCursor = items[len(items)-1].ID.String()
	}

	if !h.localizeAll(w, r, loc, locale, schemaName, items) {
		return
	}
	for _, item := range items {
		item.Data = mask(item.Data)
		h.runAfterResponse(r, schemaName, "list", item.Data)
		item.Data = fields.apply(item.Data)
	}

	respond(w, http.StatusOK, map[string]any{
		"data":        items,
		"next_cursor": nextCursor,
	})
}

// parsePopulateFromQuery builds a PopulateConfig from ?populate and ?depth
// query parameters. Supports the enhanced population syntax:
//
//	?populate=author,tags - comma-separated field names
//	?populate=author.avatar,category - dot-notation for nested population
//	?populate=* - wildcard: all relation fields at root
//	?populate=author.* - wildcard: all relations within author
//	?depth=2 - auto-populate all relations up to N levels
//	?populate=author.avatar&depth=1 - combine explicit paths + auto-depth
//
// ok is false for a depth that is not an integer from 0 to db.MaxPopulateDepth.
func parsePopulateFromQuery(r *http.Request) (cfg domain.PopulateConfig, ok bool) {
	// Parse ?populate=  (comma-separated, dot-notation for nesting)
	if pop := r.URL.Query().Get("populate"); pop != "" {
		cfg.Paths = strings.Split(pop, ",")
		for i, p := range cfg.Paths {
			cfg.Paths[i] = strings.TrimSpace(p)
		}
	}

	// Parse ?depth=  (auto-populate up to N levels, Payload CMS style)
	if d := r.URL.Query().Get("depth"); d != "" {
		n, ok := plainInt(d, 0, db.MaxPopulateDepth)
		if !ok {
			return cfg, false
		}
		cfg.MaxDepth = n
	}

	return cfg, true
}

// withoutStatus returns data without the publication status. A status moves
// through the publish and unpublish routes. An update body or a restored
// revision that carried one would move it as a side effect: a client writing
// back a body it read earlier republishes a row an editor has since
// unpublished, and restoring an older revision publishes a draft. A create
// keeps the key, so an entry can start as a draft.
func withoutStatus(data map[string]any) map[string]any {
	if _, ok := data[core.ContentStatusKey]; !ok {
		return data
	}
	out := maps.Clone(data)
	delete(out, core.ContentStatusKey)
	return out
}

// isPublished reports whether a row is public. See core.ContentPublished.
func isPublished(data map[string]any) bool {
	return core.ContentPublished(data)
}

// canReadDrafts reports whether the caller may see unpublished rows of a
// schema, on the terms core.CanReadDrafts sets for every transport.
func (h *ContentHandler) canReadDrafts(r *http.Request, schema string) bool {
	return core.CanReadDrafts(r.Context(), h.checker(), requestClaims(r), schema)
}

// draftResponse reports whether this response may carry drafts of schema,
// and when it may, marks it private. A response that can hold drafts belongs
// to the caller alone: served public with a max-age, a shared cache keyed on
// anything but the session would hand an editor's drafts to the next reader.
func (h *ContentHandler) draftResponse(w http.ResponseWriter, r *http.Request, schema string) bool {
	if !h.canReadDrafts(r, schema) {
		return false
	}
	w.Header().Set(apimw.PrivateResponseHeader, "1")
	return true
}

// checkStatusFilter refuses a list filter on any status but published from a
// caller who cannot read drafts, answering 403. The list serves only
// published rows unless the filter names a status, so without this check
// the filter is a way around that default.
func (h *ContentHandler) checkStatusFilter(w http.ResponseWriter, r *http.Request, schema string, filters map[string]any) bool {
	v, ok := filters["_status"]
	if !ok || v == core.ContentStatusPublished || h.canReadDrafts(r, schema) {
		return true
	}
	httpx.ErrorReq(w, r, http.StatusForbidden, "permission denied")
	return false
}

// refuseHiddenFilters answers 403 when a filter, a range or a sort names a
// field the caller's mask hides, and returns false after answering. The mask
// keeps the field out of the response, but a filter on it still says which
// entries hold a guessed value, so it reads the field one guess at a time,
// and a sort or a range reads its order.
func (h *ContentHandler) refuseHiddenFilters(w http.ResponseWriter, r *http.Request, schema string, columns []string) bool {
	if len(columns) == 0 {
		return true
	}
	hidden, err := h.hiddenFields(r, schema)
	switch {
	case errors.Is(err, errNoCaller):
		httpx.ErrorReq(w, r, http.StatusUnauthorized, "authentication required")
		return false
	case err != nil:
		httpx.StoreError(w, r, err, "database error")
		return false
	}
	for _, key := range columns {
		if hidden.Names(key) {
			httpx.ErrorReq(w, r, http.StatusForbidden, core.ErrHiddenFieldQueried.Error())
			return false
		}
	}
	return true
}

// listFilters reads the filters of a list or a count of one, and answers 400
// and returns false when they cannot be read.
func listFilters(w http.ResponseWriter, r *http.Request) (map[string]any, map[string]db.ListRange, []db.ListCondition, bool) {
	// ?filters[author_id]=uuid  ->  map[string]any{"author_id": "uuid"}
	filters, err := parseFilters(r)
	if err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid query parameter: filters")
		return nil, nil, nil, false
	}
	conds, ok := takeConditions(r.URL.Query(), filters)
	if !ok {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid query parameter: filters")
		return nil, nil, nil, false
	}
	ranges := takeRanges(filters)
	if conds, ok = takePaths(filters, ranges, conds); !ok {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid query parameter: filters")
		return nil, nil, nil, false
	}
	if pathConditions(conds) > db.MaxPathConditions {
		httpx.ErrorReq(w, r, http.StatusBadRequest, fmt.Sprintf(
			"invalid query parameter: filters: a list takes at most %d conditions on a related entry's fields", db.MaxPathConditions))
		return nil, nil, nil, false
	}
	return filters, ranges, conds, true
}

// parseFilters reads ?filters[col]=val query params into a map.
// Column names are not validated here: ContentStore.List checks them against a
// predefined allowlist (system columns + resolved schema fields) and returns a
// domain.ErrBadRequest error for unknown keys, which the List handler maps to HTTP 400.
//
// Returns an error when a malformed filter key is detected: specifically, any
// key that starts with "filters[" but lacks a closing "]" (e.g. filters[1=1--
// where the '=' inside the key was parsed as the HTTP KV separator). This
// prevents SQL injection payloads from silently bypassing the allowlist.
func parseFilters(r *http.Request) (map[string]any, error) {
	out := map[string]any{}
	q := r.URL.Query()
	prefix := "filters["
	for key, vals := range q {
		// Detect malformed filter keys: starts with filters[ but no closing ].
		if strings.HasPrefix(key, prefix) {
			if !strings.HasSuffix(key, "]") {
				return nil, fmt.Errorf("malformed filter key: %q (missing closing bracket)", key)
			}
			col := key[8 : len(key)-1]
			if col != "" && len(vals) > 0 {
				if _, exists := out[col]; !exists {
					out[col] = vals[0]
				}
			}
		}
	}
	return out, nil
}

// rangeOps are the bounds a list filter may put on a column, written
// filters[field][gte] and so on.
var rangeOps = []string{"gte", "lte", "gt", "lt"}

// takeRanges moves each bound that parseFilters read out of filters and into
// the ranges it answers. Any other bracketed key stays a filter, which the
// store refuses as an unknown column.
func takeRanges(filters map[string]any) map[string]db.ListRange {
	var ranges map[string]db.ListRange
	for key, v := range filters {
		for _, op := range rangeOps {
			col, ok := strings.CutSuffix(key, "]["+op)
			if !ok || col == "" {
				continue
			}
			if ranges == nil {
				ranges = map[string]db.ListRange{}
			}
			ranges[col] = withBound(ranges[col], op, v)
			delete(filters, key)
		}
	}
	return ranges
}

// withBound answers bound with the side op names set to v.
func withBound(bound db.ListRange, op string, v any) db.ListRange {
	switch op {
	case "gte":
		bound.GTE = v
	case "lte":
		bound.LTE = v
	case "gt":
		bound.GT = v
	case "lt":
		bound.LT = v
	}
	return bound
}

// conditionOps are the operators a list filter may name besides equality
// and the bounds, written filters[field][op]=value.
var conditionOps = []string{db.OpNotEqual, db.OpContains, db.OpNotContains, db.OpIn, db.OpNotIn, db.OpEmpty}

// maxConditionValues caps the values all of a list's conditions bind
// together. Fifty values on each of many fields would pass the 2100
// parameters SQL Server takes in one statement, and the list would fail
// there alone.
const maxConditionValues = 200

// takeConditions moves each filters[field][op] that parseFilters read out of
// filters. filters[field][eq] becomes the equality filters[field] is, and
// every other operator a condition. in and nin take every value of their
// key, so filters[field][in]=a&filters[field][in]=b is one condition with
// two values, and more than db.MaxListValues answers false, as do more than
// maxConditionValues across every condition. So does an eq beside an
// equality on the same field, which would be two answers to one question.
// An eq after another operator, as in filters[field][gt][eq], stays a filter
// the store refuses as an unknown column. Whether the field takes the
// operator is the store's question.
func takeConditions(query url.Values, filters map[string]any) ([]db.ListCondition, bool) {
	var conds []db.ListCondition
	total := 0
	// The keys are read before the loop moves any, so a field named like an
	// operator key is never read a second time.
	for _, key := range slices.Collect(maps.Keys(filters)) {
		v := filters[key]
		if col, ok := strings.CutSuffix(key, "][eq"); ok && col != "" && !strings.Contains(col, "][") {
			if _, both := filters[col]; both {
				return nil, false
			}
			filters[col] = v
			delete(filters, key)
			continue
		}
		for _, op := range conditionOps {
			col, ok := strings.CutSuffix(key, "]["+op)
			if !ok || col == "" {
				continue
			}
			values := []any{v}
			if op == db.OpIn || op == db.OpNotIn {
				all := query["filters["+key+"]"]
				if len(all) > db.MaxListValues {
					return nil, false
				}
				values = make([]any, len(all))
				for i, one := range all {
					values[i] = one
				}
			}
			total += len(values)
			if total > maxConditionValues {
				return nil, false
			}
			conds = append(conds, db.ListCondition{Column: col, Op: op, Values: values})
			delete(filters, key)
		}
	}
	return conds, true
}

// takePaths moves each equality and bound whose key is a path, such as
// filters[author.name]=Ann, into conds, with eq or the bound's name as its
// operator, because the store reads a path only as a condition. It answers
// false when the values of conds then pass maxConditionValues, so a path's
// values count toward the list's limit.
func takePaths(filters map[string]any, ranges map[string]db.ListRange, conds []db.ListCondition) ([]db.ListCondition, bool) {
	for key, v := range filters {
		if db.IsPath(key) {
			conds = append(conds, db.ListCondition{Column: key, Op: db.OpEqual, Values: []any{v}})
			delete(filters, key)
		}
	}
	for key, bound := range ranges {
		if !db.IsPath(key) {
			continue
		}
		for _, b := range []struct {
			op string
			v  any
		}{{"gte", bound.GTE}, {"lte", bound.LTE}, {"gt", bound.GT}, {"lt", bound.LT}} {
			if b.v != nil {
				conds = append(conds, db.ListCondition{Column: key, Op: b.op, Values: []any{b.v}})
			}
		}
		delete(ranges, key)
	}
	total := 0
	for _, c := range conds {
		total += len(c.Values)
	}
	return conds, total <= maxConditionValues
}

// pathConditions counts the conditions of conds whose key is a path.
func pathConditions(conds []db.ListCondition) int {
	n := 0
	for _, c := range conds {
		if db.IsPath(c.Column) {
			n++
		}
	}
	return n
}

// pathGate answers, for each content type a filter path reaches, whether the
// caller may read it, the fields its mask hides there and whether its drafts
// count, on the terms a direct read of that type gets. One that related refuses
// is a type the caller may not read. A type whose drafts count marks
// the answer private, as a populated relation does.
func (h *ContentHandler) pathGate(w http.ResponseWriter, r *http.Request, related func(string) bool) db.PathGate {
	return func(_ context.Context, schema string) (func(string) bool, bool, core.RowReach, bool, error) {
		if !related(schema) {
			return nil, false, core.RowReach{}, false, nil
		}
		reach, err := h.authorize(r, schema, "read")
		switch {
		case err == nil:
		case errors.Is(err, errSchemaNotAllowed), errors.Is(err, errScopeDenied), errors.Is(err, errPermissionDenied), errors.Is(err, errNoCaller):
			return nil, false, core.RowReach{}, false, nil
		default:
			return nil, false, core.RowReach{}, false, err
		}
		hidden, err := h.hiddenFields(r, schema)
		if err != nil {
			return nil, false, core.RowReach{}, false, err
		}
		return hidden.Names, h.draftResponse(w, r, schema), reach, true, nil
	}
}

// parseListSort reads ?sort=field, or ?sort=-field for the reverse order.
// No sort answers the zero value. An empty sort, a bare minus and a sort
// given twice answer false. Whether the field may be sorted by is the
// store's question, because it reads the schema.
func parseListSort(r *http.Request) (db.ListSort, bool) {
	vals, ok := r.URL.Query()["sort"]
	if !ok {
		return db.ListSort{}, true
	}
	if len(vals) != 1 {
		return db.ListSort{}, false
	}
	col, desc := strings.CutPrefix(vals[0], "-")
	if col == "" {
		return db.ListSort{}, false
	}
	return db.ListSort{Column: col, Desc: desc}, true
}

// queriedColumns answers every column a list query reads a value of: each
// filter, each range, each condition and the sort.
func queriedColumns(filters map[string]any, ranges map[string]db.ListRange, conds []db.ListCondition, sort db.ListSort) []string {
	out := make([]string, 0, len(filters)+len(ranges)+len(conds)+1)
	for col := range filters {
		out = append(out, col)
	}
	for col := range ranges {
		out = append(out, col)
	}
	for _, c := range conds {
		out = append(out, c.Column)
	}
	if sort.Column != "" {
		out = append(out, sort.Column)
	}
	return out
}

// storeError answers a failed store call and, when the answer is a 5xx, writes
// the driver error to the log. The message on the wire is deliberately static,
// so without this the whole class of engine-side content failures would reach
// the caller as "failed to create content" and the operator as nothing at all:
// a 503 in the access log with no line anywhere saying why.
func storeError(w http.ResponseWriter, r *http.Request, err error, msg string) {
	if storeRefused(w, r, err) {
		return
	}
	if errors.Is(err, core.ErrNoContentValueShaper) {
		httpx.ErrorReq(w, r, http.StatusServiceUnavailable,
			"no schema engine shapes rich text documents, so this field cannot be saved")
		return
	}
	// An install with no schema engine says so, on every route, rather than
	// letting the absence read as a missing content type or an empty page.
	if errors.Is(err, core.ErrNoSchemaEngine) {
		httpx.ErrorReq(w, r, http.StatusServiceUnavailable,
			"no schema engine is installed, so the engine cannot serve content")
		return
	}
	status := httpStatus(err)
	if status >= http.StatusInternalServerError {
		slog.ErrorContext(r.Context(), "content: "+msg, "schema", chi.URLParam(r, "schema"), "status", status, "err", err)
	}
	httpx.ErrorReq(w, r, status, msg)
}

// storeFailureStatus is httpStatus for a handler that answers the failure
// itself, after httpx.LogStoreFailure has recorded a 5xx, because the body
// carries none of the cause.
func storeFailureStatus(r *http.Request, err error) int {
	status := httpStatus(err)
	httpx.LogStoreFailure(r, status, err)
	return status
}

func httpStatus(err error) int {
	if errors.Is(err, core.ErrNoSchemaEngine) {
		return http.StatusServiceUnavailable
	}
	if errors.Is(err, domain.ErrNotFound) || errors.Is(err, core.ErrRecordRevisionNotFound) {
		return http.StatusNotFound
	}
	if errors.Is(err, domain.ErrConflict) {
		return http.StatusConflict
	}
	if errors.Is(err, domain.ErrForbidden) {
		return http.StatusForbidden
	}
	if errors.Is(err, domain.ErrUnauth) {
		return http.StatusUnauthorized
	}
	if errors.Is(err, domain.ErrBadRequest) {
		return http.StatusBadRequest
	}
	if errors.Is(err, domain.ErrValidation) {
		return http.StatusUnprocessableEntity
	}
	if plugin.IsTableNotExistError(err) {
		// relation/table does not exist: schema was deleted concurrently
		return http.StatusNotFound
	}
	return httpx.StoreStatusFor(err)
}

// contentListLimits bound a content list page: minimum 1, matching the
// OpenAPI document. The generator reads these constants, so the contract and
// the clamp cannot drift apart.
const (
	contentListMinLimit     = 1
	contentListMaxLimit     = 200
	contentListDefaultLimit = 25
)

// bulkCreateMaxItems bounds the entries of one bulk create. The OpenAPI
// document reads it too.
const bulkCreateMaxItems = 500

// clampLimit enforces safe bounds on a parsed limit query parameter. A limit
// below min is clamped to min, and one above max is clamped to max.
//
// The store already skips list-cache writes above 200. The handler-side
// clamp keeps the whole hot path (DB scan, JSON marshal, populate, cache)
// inside a known-safe window, and the cursor store applies its own clamp
// (at most 1000).
func clampLimit(limit, min, max int) int {
	if limit < min {
		return min
	}
	if limit > max {
		return max
	}
	return limit
}
