package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/internal/i18n"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// ContentHandler serves the content CRUD API for schema-defined resources.
type ContentHandler struct {
	store     *db.ContentStore
	schemas   core.SchemaSource
	rules     core.ContentRules // nil = every write is refused
	hooks     *hooks.Registry
	perms     core.PermissionCheckerProvider   // nil = the kernel's role-only checker
	localizer core.ContentLocalizerProvider    // nil = reads ignore any locale
	revisions core.RecordRevisionStoreProvider // nil = no plugin keeps revisions

	// streamHeartbeat is how often an idle change stream writes a comment.
	// Zero is contentStreamHeartbeat. Each write moves the write deadline two
	// heartbeats ahead, so it also sets how long a client that stops reading
	// holds its connection.
	streamHeartbeat time.Duration
	// streamDeadlineWarn keeps the warning about a chain that cannot move the
	// write deadline to one line, since every stream through it fails the
	// same way. A pointer, so a copy of the handler shares it. Nil warns on
	// every stream.
	streamDeadlineWarn *sync.Once
	// streamCredential asks whether the credential a change stream opened
	// with still admits its caller, before each event. The router sets it
	// from the checks every request passes. Nil asks nothing, which is a
	// handler built outside the router.
	streamCredential func(*http.Request) error
	// streamSlots counts the change streams open on this instance, so no
	// credential or tenant holds more than its cap. A pointer, so a copy of
	// the handler counts against the same caps. Nil caps nothing, which is a
	// handler built outside the router.
	streamSlots *streamSlots
}

// revisionStore resolves the store that keeps revision history, or answers
// 503 and reports false. A build with no plugin keeping revisions has no
// history, and saying so is the only honest answer: an empty list reads as a
// record that was never edited, and a 404 reads as a record that is not
// there. Both are wrong in the way that looks like data loss.
func (h *ContentHandler) revisionStore(w http.ResponseWriter, r *http.Request) (core.RecordRevisionStore, bool) {
	if h.revisions != nil {
		if s := h.revisions.RecordRevisionStore(); s != nil {
			return s, true
		}
	}
	httpx.ErrorReq(w, r, http.StatusServiceUnavailable, "revision history is unavailable: no plugin keeps it")
	return nil, false
}

// logContentFailure logs the failure of a plugin or the store that the answer
// does not name. The error can hold the database driver's text, and a tenant's
// admins read every line filed under it, so the line is filed under no tenant
// and names it in its own key.
func logContentFailure(r *http.Request, level slog.Level, msg, schema string, err error, args ...any) {
	ctx := r.Context()
	args = append([]any{"tenant", core.TenantIDFromCtx(ctx), "schema", schema, "err", err}, args...)
	slog.Log(core.LogContextWithoutTenant(ctx), level, msg, args...)
}

// snapshot records the state of a record before the write that replaces it.
// A failure never fails the write: the update the caller asked for has
// already been validated and the history is the secondary record. With no
// plugin keeping revisions there is nothing to record and nothing to warn
// about, which is the ordinary state of a build without one.
func (h *ContentHandler) snapshot(r *http.Request, schemaName string, id uuid.UUID, data map[string]any) {
	if h.revisions == nil {
		return
	}
	store := h.revisions.RecordRevisionStore()
	if store == nil {
		return
	}
	if err := store.SaveRecordRevision(r.Context(), schemaName, id, data, actorID(r)); err != nil {
		logContentFailure(r, slog.LevelWarn, "content: pre-update snapshot failed", schemaName, err, "id", id)
	}
}

// readLocale resolves the locale a read is served in and the localizer that
// serves it. Both are empty when no plugin has registered a localizer: the
// locale parameter is then not even parsed, so a read ignores any locale the
// request carries. With a localizer the query parameter wins over
// Accept-Language, and a parameter that is not a language tag is a 400.
// Returns false after answering.
//
// The response then depends on Accept-Language whenever a localizer is
// registered, whether or not this request named a locale, and the content
// routes are served with a public cache policy: Vary says so, or a shared
// cache would hand one caller's language to the next.
func (h *ContentHandler) readLocale(w http.ResponseWriter, r *http.Request) (core.ContentLocalizer, string, bool) {
	if h.localizer == nil {
		return nil, "", true
	}
	loc := h.localizer.ContentLocalizer()
	if loc == nil {
		return nil, "", true
	}
	w.Header().Add("Vary", "Accept-Language")
	locale, err := core.RequestedLocale(r)
	if err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid query parameter: locale")
		return nil, "", false
	}
	return loc, locale, true
}

// localize serves item's fields in locale through loc, when both are set,
// and records the locale they came from on the item. A localizer failure
// is a store failure: the read is answered 503 rather than served in the
// wrong language, and false is returned after answering. Runs before the
// field mask, so a masked field a translation carries stays masked.
func (h *ContentHandler) localize(w http.ResponseWriter, r *http.Request, loc core.ContentLocalizer, locale string, item *domain.Content) bool {
	if loc == nil || locale == "" || item == nil {
		return true
	}
	data, resolved, err := loc.Localize(r.Context(), item.SchemaName, item.ID.String(), locale, item.Data)
	if err != nil {
		logContentFailure(r, slog.LevelWarn, "content: localizer failed", item.SchemaName, err, "locale", locale)
		httpx.ErrorReq(w, r, http.StatusServiceUnavailable, "localization unavailable")
		return false
	}
	item.Data = data
	item.ResolvedLocale = resolved
	return true
}

// localizeAll is localize for a page of schemaName's entries. A localizer
// that answers a page at once is asked once, and any other once per entry.
func (h *ContentHandler) localizeAll(w http.ResponseWriter, r *http.Request, loc core.ContentLocalizer, locale, schemaName string, items []*domain.Content) bool {
	if loc == nil || locale == "" || len(items) == 0 {
		return true
	}
	batch, ok := loc.(core.BatchContentLocalizer)
	if !ok {
		for _, item := range items {
			if !h.localize(w, r, loc, locale, item) {
				return false
			}
		}
		return true
	}
	ids := make([]string, len(items))
	data := make([]map[string]any, len(items))
	for i, item := range items {
		ids[i] = item.ID.String()
		data[i] = item.Data
	}
	out, resolved, err := batch.LocalizeAll(r.Context(), schemaName, ids, locale, data)
	if err == nil && (len(out) != len(items) || len(resolved) != len(items)) {
		err = fmt.Errorf("localizer answered %d entries and %d locales for %d", len(out), len(resolved), len(items))
	}
	if err != nil {
		logContentFailure(r, slog.LevelWarn, "content: localizer failed", schemaName, err, "locale", locale)
		httpx.ErrorReq(w, r, http.StatusServiceUnavailable, "localization unavailable")
		return false
	}
	for i, item := range items {
		item.Data = out[i]
		item.ResolvedLocale = resolved[i]
	}
	return true
}

// contentMethodWrites says whether a content handler's method string is a
// write. It is the only place the two sets are named, so a handler added later
// that passes an unrecognized method is treated as a write and gated by the
// stricter half rather than slipping past.
func contentMethodWrites(method string) bool {
	switch method {
	case "list", "get":
		return false
	default:
		return true
	}
}

// checkTransport refuses a request the schema does not serve over REST.
//
// A schema that is off here is absent rather than forbidden, so it answers 404:
// the content API genuinely has no such resource, and a 403 would confirm the
// schema exists to a caller who is not meant to see it at all. A schema served
// read-only answers 405 to a write, which is the accurate statement that the
// resource exists and the method does not apply to it.
//
// A schema that cannot be loaded is served, and so is every schema when no
// schema store is wired. The gate narrows a surface that is open by default,
// so neither a failed read nor a handler assembled without a store may close a
// schema whose definition never restricted it.
func (h *ContentHandler) checkTransport(w http.ResponseWriter, r *http.Request, schema, method string) bool {
	if h.schemas == nil {
		return true
	}
	s, err := h.schemas.GetByName(r.Context(), schema)
	if err != nil || s == nil {
		return true
	}
	if !s.Transports.Serves(core.TransportREST) {
		httpx.ErrorReq(w, r, http.StatusNotFound, "content type not found")
		return false
	}
	if contentMethodWrites(method) {
		if !s.Transports.CanWrite(core.TransportREST) {
			httpx.ErrorReq(w, r, http.StatusMethodNotAllowed, "content type is read-only over this transport")
			return false
		}
		return true
	}
	if !s.Transports.CanRead(core.TransportREST) {
		httpx.ErrorReq(w, r, http.StatusMethodNotAllowed, "content type is write-only over this transport")
		return false
	}
	return true
}

// runBeforeRequest gates the transport, then fires the BeforeRequest hook.
// Returns false if the handler should abort.
func (h *ContentHandler) runBeforeRequest(w http.ResponseWriter, r *http.Request, schema, method string) bool {
	if !h.checkTransport(w, r, schema, method) {
		return false
	}
	if err := h.hooks.Run(r.Context(), hooks.Event{
		Type:   hooks.BeforeRequest,
		Schema: schema,
		Method: method,
		Data:   map[string]any{"method": method},
	}); err != nil {
		httpx.ErrorReq(w, r, http.StatusForbidden, "blocked by pre-request hook")
		return false
	}
	return true
}

// relatedGate returns what tells, for each type a read about listed reaches,
// whether its entries may be in the answer: they are read over REST, and no
// BeforeRequest hook refuses a list of them. Whether the caller may read them is
// a question of its own. It asks once for each type of the request, and never
// for listed, which its own handler has asked about.
func (h *ContentHandler) relatedGate(r *http.Request, listed string) func(schema string) bool {
	served := map[string]bool{core.TableName(listed): true}
	return func(schema string) bool {
		table := core.TableName(schema)
		ok, asked := served[table]
		if !asked {
			ok = h.relatedServed(r, schema)
			served[table] = ok
		}
		return ok
	}
}

func (h *ContentHandler) relatedServed(r *http.Request, schema string) bool {
	if h.schemas != nil {
		s, err := h.schemas.GetByName(r.Context(), schema)
		if err == nil && s != nil && !s.Transports.CanRead(core.TransportREST) {
			return false
		}
	}
	return h.hooks.Run(r.Context(), hooks.Event{
		Type:   hooks.BeforeRequest,
		Schema: schema,
		Method: "list",
		Data:   map[string]any{"method": "list"},
	}) == nil
}

// publishAfter fires the after-write lifecycle event through the one builder
// every content writer shares, so a plugin subscribed to the event sees the
// same shape whichever transport carried the write. The write has committed,
// so the response still answers when a subscriber fails. The registry logs
// the failure with the plugin it belongs to, at most one line per plugin and
// event every ten seconds, with the count of failures since the last line.
func (h *ContentHandler) publishAfter(r *http.Request, action core.EventType, schema, id string, before, after map[string]any) {
	_ = core.PublishContentEvent(r.Context(), h.hooks, core.SourceEngine, action, schema, id, before, after)
}

// runAfterResponse fires the AfterResponse hook on a data map in-place.
// Errors are logged and ignored (non-blocking).
func (h *ContentHandler) runAfterResponse(r *http.Request, schema, method string, data map[string]any) {
	_ = h.hooks.Run(r.Context(), hooks.Event{ // err suppressed: after-action hooks are best-effort
		Type:   hooks.AfterResponse,
		Schema: schema,
		Method: method,
		Data:   data,
	})
}

// checker is the authorization this handler enforces. Never nil: with no rule
// engine supplied it is the kernel's role-only checker, which allows
// super_admin everything and admin every schema, and refuses every other role
// on a schema, so an install without a rule engine is closed, not open.
//
// Read per request, never held: the plugin that owns the rules registers its
// checker when it starts and clears it when it stops, so a request served
// after it stops falls back rather than calling into a stopped plugin.
func (h *ContentHandler) checker() core.PermissionChecker {
	if h.perms != nil {
		if c := h.perms.PermissionChecker(); c != nil {
			return c
		}
	}
	return core.RoleOnlyPermissionChecker{}
}

// checkPermission reports whether the caller's roles allow action on schema,
// answering 403 when they do not and 503 when the rules cannot be read.
//
// A session and an API key are judged alike: the key's roles go through the
// same rules a user's do. A credential limited to a list of schemas is
// refused any schema outside it before the rules are asked.
//
// No caller at all is refused. requireAuth runs first on every route that
// reaches here, so a missing caller means the handler was mounted without it,
// and an authorization gate that waves through what it cannot identify is
// open to everyone.
//
// super_admin is exempt, as it is at every other authorization gate. The rule
// store ships empty and only a super_admin can write to it, so without the
// exemption a fresh install answers 403 to every content request whatever the
// caller's role, and the one role able to grant access is the one refused.
//
// It answers with the rows of schema the caller reaches for action, which
// every read and write of a row holds itself to.
func (h *ContentHandler) checkPermission(w http.ResponseWriter, r *http.Request, schema, action string) (core.RowReach, bool) {
	reach, err := h.authorize(r, schema, action)
	switch {
	case err == nil:
		return reach, true
	case errors.Is(err, errNoCaller):
		httpx.ErrorReq(w, r, http.StatusUnauthorized, "authentication required")
	case errors.Is(err, errSchemaNotAllowed):
		httpx.ErrorReq(w, r, http.StatusForbidden, "content type not allowed for this credential")
	case errors.Is(err, errScopeDenied):
		httpx.ErrorReq(w, r, http.StatusForbidden, "insufficient scope")
	case errors.Is(err, errPermissionDenied):
		httpx.ErrorReq(w, r, http.StatusForbidden, "permission denied")
	case errors.Is(err, core.ErrNoSchemaEngine):
		storeError(w, r, err, "")
	default:
		httpx.StoreError(w, r, err, "database error")
	}
	return core.RowReach{}, false
}

// The refusals authorize reports, shared with every other content transport
// so a refusal means the same thing whichever one the caller used.
var (
	errNoCaller         = core.ErrNoCaller
	errSchemaNotAllowed = core.ErrSchemaNotAllowed
	errScopeDenied      = core.ErrScopeDenied
	errPermissionDenied = core.ErrPermissionDenied
)

// authorize is checkPermission without the response, for a caller that has
// to decide what to do with a refusal itself, such as a populated relation
// that is left out rather than failing the read it belongs to.
func (h *ContentHandler) authorize(r *http.Request, schema, action string) (core.RowReach, error) {
	return authorizeRows(r.Context(), h.checker(), h.schemas, requestClaims(r), schema, action)
}

// maskFor resolves this request's field mask once and returns the function
// that applies it to an entry. Returns false after answering when the mask
// cannot be resolved, because a read served with fields the caller may not
// see is worse than a read that fails.
//
// One resolution per request, not one per entry. A list of a hundred entries
// asked for the same mask a hundred times, once per role each time.
//
// A checker with no field rules does not implement core.FieldMasker, and the
// kernel's role-only checker is one of those: a mask only ever comes from a
// rule, so an install with no rule store hides nothing.
func (h *ContentHandler) maskFor(w http.ResponseWriter, r *http.Request, schema string) (func(map[string]any) map[string]any, bool) {
	hidden, ok := h.hiddenFor(w, r, schema)
	if !ok {
		return nil, false
	}
	return hidden.Apply, true
}

// hiddenFor is maskFor returning the hidden fields themselves, for a read
// that checks names against the mask as well as applying it.
func (h *ContentHandler) hiddenFor(w http.ResponseWriter, r *http.Request, schema string) (core.HiddenFields, bool) {
	hidden, err := h.hiddenFields(r, schema)
	switch {
	case err == nil:
		return hidden, true
	case errors.Is(err, errNoCaller):
		httpx.ErrorReq(w, r, http.StatusUnauthorized, "authentication required")
	default:
		httpx.StoreError(w, r, err, "database error")
	}
	return nil, false
}

// hiddenFields resolves the fields of schema the caller may not read, with
// each relation's column and populated record hidden together through the
// schema's own definition. A schema the source does not know keeps the names
// the rule gave, since no read of it can succeed. A source that cannot answer
// fails the read, because guessing which column a relation uses could serve
// the one the rule meant to hide.
func (h *ContentHandler) hiddenFields(r *http.Request, schema string) (core.HiddenFields, error) {
	return h.hiddenFieldsBy(r, h.schemas, schema)
}

// hiddenFieldsBy is hiddenFields with the definition read from schemas.
func (h *ContentHandler) hiddenFieldsBy(r *http.Request, schemas core.SchemaSource, schema string) (core.HiddenFields, error) {
	hidden, err := core.ContentHiddenFields(r.Context(), h.checker(), requestClaims(r), schema)
	if err != nil || len(hidden) == 0 || schemas == nil {
		return hidden, err
	}
	sc, err := schemas.GetByName(r.Context(), schema)
	switch {
	case errors.Is(err, core.ErrSchemaNotFound) || errors.Is(err, core.ErrNotFound) || errors.Is(err, domain.ErrNotFound) || (err == nil && sc == nil):
		return hidden, nil
	case err != nil:
		return nil, fmt.Errorf("field mask %s: %w", schema, err)
	}
	return hidden.WithRelations(sc.Fields), nil
}

// populate resolves ?populate= and ?depth= on items, putting every relation
// the walk reaches through the same checks a direct read of its target gets.
// A relation into a schema the caller may not read, by its credential's list
// or by the rules, is left out of the entry, and so is one related refuses.
// One it may read comes back with the target's field mask applied.
//
// A relation the store cannot read, or a rule store that cannot answer,
// fails the read rather than serving the relation empty, and a walk past its
// bounds is refused rather than cut short. A has_one or has_many whose key
// cannot be read is refused when the request names it, and left out when a
// wildcard or a depth reaches it. A relation field the caller's mask hides
// on the items' own type is not read. populate reports false after writing
// the answer.
func (h *ContentHandler) populate(w http.ResponseWriter, r *http.Request, items []*domain.Content, hidden core.HiddenFields, related func(string) bool) bool {
	cfg, ok := parsePopulateFromQuery(r)
	if !ok {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid query parameter: depth")
		return false
	}
	if cfg.IsEmpty() || len(items) == 0 {
		return true
	}
	var ruleErr error
	type decision struct {
		mask   func(map[string]any) map[string]any
		hides  func(string) bool
		drafts bool
		rows   core.RowReach
		ok     bool
	}
	decided := map[string]decision{}
	gate := func(_ context.Context, f domain.SchemaField) (func(map[string]any) map[string]any, func(string) bool, bool, core.RowReach, bool) {
		target := f.RelationTo
		if d, seen := decided[target]; seen {
			return d.mask, d.hides, d.drafts, d.rows, d.ok
		}
		d := decision{}
		// A relation into a content type that was deleted stays declared on
		// the type that pointed at it, so a wildcard read of that type would
		// otherwise fail for good. It is left out, as the delivery routes
		// leave it out.
		if h.schemas != nil {
			sc, err := h.schemas.GetByName(r.Context(), target)
			switch {
			case errors.Is(err, core.ErrSchemaNotFound) || errors.Is(err, core.ErrNotFound) || errors.Is(err, domain.ErrNotFound) || (err == nil && sc == nil):
				decided[target] = d
				return nil, nil, false, core.RowReach{}, false
			case err != nil:
				ruleErr = err
				decided[target] = d
				return nil, nil, false, core.RowReach{}, false
			}
		}
		if !related(target) {
			decided[target] = d
			return nil, nil, false, core.RowReach{}, false
		}
		reach, err := h.authorize(r, target, "read")
		switch {
		case err == nil:
			hidden, mErr := h.hiddenFields(r, target)
			if mErr != nil {
				ruleErr = mErr
				break
			}
			mask := hidden.Apply
			// A related row is held to the rule its own schema's reads
			// follow: a draft is served to a caller who may read drafts
			// there, and to anyone else it is absent.
			drafts := h.draftResponse(w, r, target)
			if !drafts {
				mask = publishedOnly(mask)
			}
			d = decision{mask: mask, hides: hidden.Names, drafts: drafts, rows: reach, ok: true}
		case errors.Is(err, errSchemaNotAllowed), errors.Is(err, errScopeDenied), errors.Is(err, errPermissionDenied), errors.Is(err, errNoCaller):
		default:
			ruleErr = err
		}
		decided[target] = d
		return d.mask, d.hides, d.drafts, d.rows, d.ok
	}
	err := h.store.PopulateStrict(r.Context(), items, cfg, hidden.Names, gate)
	var keyErr *db.InverseKeyError
	switch {
	case ruleErr != nil:
		httpx.StoreError(w, r, ruleErr, "database error")
		return false
	case errors.Is(err, db.ErrPopulateTooLarge):
		httpx.ErrorReq(w, r, http.StatusBadRequest, populateTooLarge)
		return false
	case errors.As(err, &keyErr):
		// The names come from the type's definition, which the caller may
		// read, and say which part of populate to drop or which field's
		// relation_fk_name to set.
		httpx.ErrorReq(w, r, http.StatusBadRequest, fmt.Sprintf(
			"invalid query parameter: populate names %s, and no single key on %s points back to read it by: set its relation_fk_name or leave it out",
			keyErr.Field, keyErr.Target))
		return false
	case err != nil:
		httpx.StoreError(w, r, err, "related entries could not be read")
		return false
	}
	return true
}

// populateTooLarge refuses a walk past its bounds with what the caller can
// narrow.
const populateTooLarge = "populate reaches more related entries than one read serves: name fewer relations, a smaller depth or a smaller page"

// publishedOnly wraps a field mask so an unpublished record is hidden, which
// the populate walk serves as a null relation or leaves out of a list.
func publishedOnly(mask func(map[string]any) map[string]any) func(map[string]any) map[string]any {
	return func(data map[string]any) map[string]any {
		if !isPublished(data) {
			return nil
		}
		return mask(data)
	}
}

// validatePatch validates the body of a partial update: only the fields it
// carries, read against the stored entry for cross-field rules. Returns true
// if the patch is valid, and false if the refusal has been written to w.
//
// A patch that passes has its integer and decimal values rewritten in the form
// the store binds, so the hooks after it read that form.
func (h *ContentHandler) validatePatch(w http.ResponseWriter, r *http.Request, s *domain.Schema, patch, current map[string]any) bool {
	errs, err := h.contentRules().ValidatePatch(r.Context(), s, patch, current)
	if err != nil {
		rulesUnavailable(w, r, err)
		return false
	}
	if len(errs) == 0 {
		exactValues(s, patch)
		return true
	}
	respondValidation(w, r, errs)
	return false
}

// prepareCreate fills the declared defaults into data and validates the
// result, in that order: a required field with a default is satisfied by
// omission on a create, which validating first would refuse. The update path does
// not fill defaults, since an omitted field there is one to leave alone.
// Returns the data to insert, or false when the refusal has been written.
// Its integer and decimal values are in the form the store binds, as
// validatePatch leaves them.
func (h *ContentHandler) prepareCreate(w http.ResponseWriter, r *http.Request, s *domain.Schema, data map[string]any) (map[string]any, bool) {
	data, errs, err := h.contentRules().PrepareCreate(r.Context(), s, data)
	if err != nil {
		rulesUnavailable(w, r, err)
		return nil, false
	}
	if len(errs) > 0 {
		respondValidation(w, r, errs)
		return nil, false
	}
	exactValues(s, data)
	return data, true
}

// rulesUnavailable answers a write the content rules could not check. Every
// such error is 503 whatever it wraps: the rules failed to answer, so a
// not-found, a conflict or a validation sentinel inside it says nothing about
// the entry the caller sent. The cause goes to the log, never the wire.
func rulesUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	logContentFailure(r, slog.LevelError, "content: content rules unavailable", chi.URLParam(r, "schema"), err)
	msg := "the content rules could not be checked, so the write was not stored"
	if errors.Is(err, core.ErrNoContentRules) {
		msg = "the schema engine supplies no content rules, so the engine cannot accept content writes"
	}
	httpx.ErrorReq(w, r, http.StatusServiceUnavailable, msg)
}

// contentRules is the registered schema engine's rules. A handler built
// without any refuses every write rather than storing it unchecked.
func (h *ContentHandler) contentRules() core.ContentRules {
	if h.rules == nil {
		return core.AbsentContentRules{}
	}
	return h.rules
}

func (h *ContentHandler) schemaForValidation(w http.ResponseWriter, r *http.Request, schemaName string) (*domain.Schema, bool) {
	s, err := h.schemas.GetByName(r.Context(), schemaName)
	if err != nil {
		storeError(w, r, err, "failed to load content type for validation")
		return nil, false
	}
	return s, true
}

// storeRefused answers a write the store refused for a value the caller
// sent, as validation errors naming each field, and reports whether it did.
// That is a relation naming no entry of the caller's tenant, or values the
// shaper refused. A row another tenant holds and a row nobody holds get the
// same answer, so it says nothing about other tenants.
func storeRefused(w http.ResponseWriter, r *http.Request, err error) bool {
	var shaped *core.ContentValueError
	if errors.As(err, &shaped) {
		respondValidation(w, r, shaped.Failures)
		return true
	}
	var refused *core.RelationTargetError
	if !errors.As(err, &refused) {
		return false
	}
	respondValidation(w, r, []core.SchemaValidationError{{
		Field: refused.Field,
		Code:  string(i18n.CodeValidationRelationTarget),
		Rule:  "relation",
	}})
	return true
}

// respondValidation answers 422 with each failure rendered in the locale the
// request resolved, as a JSON array under "errors".
func respondValidation(w http.ResponseWriter, r *http.Request, errs []core.SchemaValidationError) {
	type localized struct {
		Field   string `json:"field"`
		Message string `json:"message"`
		Code    string `json:"code"`
		Rule    string `json:"rule"`
	}
	rendered := i18n.LocalizeValidation(i18n.LocaleFromCtx(r.Context()), errs)
	out := make([]localized, len(rendered))
	for i, e := range rendered {
		out[i] = localized{Field: e.Field, Message: e.Message, Code: e.Code, Rule: e.Rule}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": out})
}
