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
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	apimw "github.com/lyeve-labs/lyeve-core/internal/middleware"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// The public delivery routes serve the published entries of the types a
// tenant marked for public delivery to anyone, with no credential, in a form
// a shared cache may keep. The answer depends on the host and the URL alone:
// the tenant comes from the host, every parameter is held to a strict
// grammar, and a request that carries a credential is refused.

// The delivery grammar's bounds. A value outside them is refused rather than
// clamped, because a clamped value is a second URL for one body.
const (
	deliveryMaxOffset      = 10000
	deliveryMaxFilters     = 4
	deliveryMaxFilterValue = 255
	deliveryMaxPopulate    = 8
	deliveryMaxDepth       = 2
)

// The delivery lifetimes past the two the configuration sets.
// stale-if-error is short so a withdrawn entry stands for at most ten minutes
// while the origin fails.
const (
	deliveryStaleWhileRevalidate = 60 * time.Second
	deliveryStaleIfError         = 600 * time.Second
)

// deliveryPreflightMaxAge is how long a browser may keep a delivery
// preflight answer, in seconds. The answer never changes with the
// configuration, so a browser may keep it as long as it allows.
const deliveryPreflightMaxAge = "86400"

// deliveryFiltersRefused is the one answer to a filter the grammar does not
// admit, whether the field is unknown, private or a relation into a type that
// is not marked, so a filter cannot tell a hidden field from a missing one.
const deliveryFiltersRefused = "invalid query parameter: filters"

// deliverySortRefused is the one answer to a sort the grammar does not admit,
// for the reason deliveryFiltersRefused is one answer.
const deliverySortRefused = "invalid query parameter: sort"

// deliveryCachePolicy is what a delivery answer is served with. The routes
// refuse every credentialed request, so the answer varies by no credential.
func deliveryCachePolicy(maxAge, sharedMaxAge time.Duration) apimw.CachePolicy {
	return apimw.CachePolicy{
		Public:               true,
		MaxAge:               maxAge,
		SharedMaxAge:         sharedMaxAge,
		StaleWhileRevalidate: deliveryStaleWhileRevalidate,
		StaleIfError:         deliveryStaleIfError,
		RefusesCredentials:   true,
	}
}

// refuseCredentials answers 400 to a delivery request that carries a
// credential. By the time a route runs, the credential's tenant has replaced
// the host's, so serving it would put one tenant's answer under another
// tenant's URL. The refusal keeps the default no-store, so no cache keeps it.
func refuseCredentials(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if apimw.CarriesCredential(r) {
			httpx.ErrorReq(w, r, http.StatusBadRequest, "the delivery routes take no credential, so send the request without one")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// deliveryCORS lets every site read a delivery answer, whatever CORS_ORIGINS
// names. A reflected origin would add Vary: Origin and split each cached
// entry per site, and a cache that ignores Vary would hand one site's header
// to another. The wildcard is safe on a path that reads no credential, and
// credentials are never allowed with it.
func deliveryCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Del("Access-Control-Allow-Credentials")
		var vary []string
		for _, v := range h.Values("Vary") {
			for _, m := range strings.Split(v, ",") {
				if m = strings.TrimSpace(m); m != "" && !strings.EqualFold(m, "Origin") {
					vary = append(vary, m)
				}
			}
		}
		h.Del("Vary")
		if len(vary) > 0 {
			h.Set("Vary", strings.Join(vary, ", "))
		}
		next.ServeHTTP(w, r)
	})
}

// deliveryPreflight answers a preflight to a delivery path for any origin,
// before the router's CORS answer, which names only the CORS_ORIGINS sites.
// It allows the two reads and the two revalidation headers, never a
// credential or a credential header, so a site can read an answer with no
// help from the operator. Every other request passes through.
func deliveryPreflight(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodOptions || !isDeliveryPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, HEAD")
		h.Set("Access-Control-Allow-Headers", "If-None-Match, If-Modified-Since")
		h.Set("Access-Control-Max-Age", deliveryPreflightMaxAge)
		w.WriteHeader(http.StatusNoContent)
	})
}

// isDeliveryPath reports whether path is one the two delivery routes serve:
// /api/v1/delivery/{schema} or /api/v1/delivery/{schema}/{id}.
func isDeliveryPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/v1/delivery/")
	if !ok {
		return false
	}
	segs := strings.Split(rest, "/")
	if len(segs) > 2 {
		return false
	}
	for _, seg := range segs {
		if seg == "" {
			return false
		}
	}
	return true
}

// deliveryQuery is a delivery request's parameters once the grammar admits
// them.
type deliveryQuery struct {
	limit    int
	offset   int
	filters  map[string]string
	lists    map[string][]string
	populate domain.PopulateConfig
	fields   []string
	sort     db.ListSort
	locale   string
}

// parseDeliveryQuery holds the query to the delivery grammar, answering 400
// and returning false for anything outside it: an unknown or repeated
// parameter, a number out of range or not written plainly, more than four
// filters or eight populate paths, a populate path past two segments or with
// a wildcard or a field mask, a filter value over 255 characters, or a name in
// fields that deliveryFieldNames refuses, or a locale that is not a language
// tag as written. A read by id takes populate, depth, fields and locale only.
// Whether
// each path names a relation delivery follows is checked against the
// definition, by deliveryPaths, and each name in fields by resolveFields.
func parseDeliveryQuery(w http.ResponseWriter, r *http.Request, list bool) (deliveryQuery, bool) {
	q := deliveryQuery{limit: contentListDefaultLimit, filters: map[string]string{}}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid query string")
		return q, false
	}
	refuse := func(msg string) (deliveryQuery, bool) {
		httpx.ErrorReq(w, r, http.StatusBadRequest, msg)
		return q, false
	}
	for key, vals := range values {
		col, isFilter := strings.CutPrefix(key, "filters[")
		col, closed := strings.CutSuffix(col, "]")
		if list && isFilter && closed && listFilter(col) {
			if len(vals) > db.MaxListValues || len(q.filters)+len(q.lists) == deliveryMaxFilters {
				return refuse(deliveryFiltersRefused)
			}
			for _, v := range vals {
				if len(v) > deliveryMaxFilterValue {
					return refuse(deliveryFiltersRefused)
				}
			}
			if q.lists == nil {
				q.lists = map[string][]string{}
			}
			q.lists[col] = vals
			continue
		}
		if len(vals) != 1 {
			return refuse("a query parameter is repeated")
		}
		v := vals[0]
		switch {
		case key == "populate":
			paths := strings.Split(v, ",")
			if len(paths) > deliveryMaxPopulate {
				return refuse("invalid query parameter: populate")
			}
			for i, p := range paths {
				paths[i] = strings.TrimSpace(p)
				if paths[i] == "" || strings.ContainsAny(paths[i], "*{}") || strings.Count(paths[i], ".") >= deliveryMaxDepth {
					return refuse("invalid query parameter: populate")
				}
			}
			q.populate.Paths = paths
		case key == "depth":
			n, ok := plainInt(v, 0, deliveryMaxDepth)
			if !ok {
				return refuse("invalid query parameter: depth")
			}
			q.populate.MaxDepth = n
		case key == "fields":
			names, ok := deliveryFieldNames(v)
			if !ok {
				return refuse(fieldsRefused)
			}
			q.fields = names
		case key == "locale":
			if !core.ValidLocaleTag(v) {
				return refuse("invalid query parameter: locale")
			}
			q.locale = v
		case list && key == "limit":
			n, ok := plainInt(v, contentListMinLimit, contentListMaxLimit)
			if !ok {
				return refuse("invalid query parameter: limit")
			}
			q.limit = n
		case list && key == "offset":
			n, ok := plainInt(v, 0, deliveryMaxOffset)
			if !ok {
				return refuse("invalid query parameter: offset")
			}
			q.offset = n
		case list && key == "sort":
			col, desc := strings.CutPrefix(v, "-")
			if col == "" {
				return refuse(deliverySortRefused)
			}
			q.sort = db.ListSort{Column: col, Desc: desc}
		case list && isFilter && closed && col != "":
			if len(v) > deliveryMaxFilterValue || len(q.filters)+len(q.lists) == deliveryMaxFilters {
				return refuse(deliveryFiltersRefused)
			}
			q.filters[col] = v
		default:
			return refuse("unknown query parameter")
		}
	}
	return q, true
}

// listFilter reports whether the filter key col names in or nin, the
// operators that take their key repeated, one value each.
func listFilter(col string) bool {
	return strings.HasSuffix(col, "]["+db.OpIn) || strings.HasSuffix(col, "]["+db.OpNotIn)
}

// deliveryFieldNames reads a fields value under the delivery grammar. A name
// that is empty or padded with space, a name given twice and a name every
// entry carries anyway are refused, because each would be a second URL for
// one body. The order stays free, as populate's does.
func deliveryFieldNames(v string) ([]string, bool) {
	names := strings.Split(v, ",")
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		if n == "" || strings.TrimSpace(n) != n || entryFields[n] || seen[n] {
			return nil, false
		}
		seen[n] = true
	}
	return names, true
}

// plainInt reads v as a whole number from min to max, written the way
// strconv writes it, so "05" and "+5" are not a second spelling of 5.
func plainInt(v string, min, max int) (int, bool) {
	n, err := strconv.Atoi(v)
	if err != nil || strconv.Itoa(n) != v || n < min || n > max {
		return 0, false
	}
	return n, true
}

// deliveryReader resolves, once per request, which types the request's
// tenant serves on delivery and what of each is hidden.
type deliveryReader struct {
	h      *ContentHandler
	ctx    context.Context
	open   map[string]*core.Schema
	hidden map[string]core.HiddenFields
}

func (h *ContentHandler) deliveryReader(ctx context.Context) *deliveryReader {
	return &deliveryReader{h: h, ctx: ctx, open: map[string]*core.Schema{}, hidden: map[string]core.HiddenFields{}}
}

// schema returns the tenant's definition of name when delivery serves it,
// and nil when it does not: no such type, a name spelled otherwise than it
// is stored, a type its tenant has not marked, one REST does not read, or one
// some rule narrows to a caller's rows, because delivery knows no caller to
// hold them to. A definition or a rule that cannot be read is an error, so
// the path fails closed.
func (d *deliveryReader) schema(name string) (*core.Schema, error) {
	if sc, seen := d.open[name]; seen {
		return sc, nil
	}
	sc, err := d.h.schemas.GetByName(d.ctx, name)
	switch {
	case errors.Is(err, core.ErrSchemaNotFound) || errors.Is(err, core.ErrNotFound) || errors.Is(err, domain.ErrNotFound):
		sc = nil
	case err != nil:
		return nil, fmt.Errorf("delivery schema %s: %w", name, err)
	case sc == nil || sc.Name != name || !sc.PublicDelivery || !sc.Transports.CanRead(core.TransportREST):
		sc = nil
	}
	if sc != nil {
		whole, err := d.servesEveryRow(sc)
		if err != nil {
			return nil, fmt.Errorf("delivery schema %s: %w", name, err)
		}
		if !whole {
			sc = nil
		}
	}
	d.open[name] = sc
	return sc, nil
}

// servesEveryRow reports whether a caller nobody knows reaches every row of
// sc. A type that keeps private rows is never served, whatever the rules
// answer. For any other, rules that know about rows are asked, because a checker may
// narrow even a caller nobody knows. The rules that ship with the product give
// a caller with no role and no person every row, so under them this narrows
// nothing.
func (d *deliveryReader) servesEveryRow(sc *core.Schema) (bool, error) {
	if sc.KeepsPrivateRows() {
		return false, nil
	}
	scoper, ok := d.h.checker().(core.RowScoper)
	if !ok {
		return true, nil
	}
	scope, err := scoper.RowScope(d.ctx, &core.AuthClaims{}, sc.Name, core.ActionRead)
	return scope.All, err
}

// hiddenFields is what delivery leaves out of an entry of sc: every field
// marked private and every relation into a type delivery does not serve,
// with a belongs_to relation's column and populated record hidden together.
func (d *deliveryReader) hiddenFields(sc *core.Schema) (core.HiddenFields, error) {
	if hidden, seen := d.hidden[sc.Name]; seen {
		return hidden, nil
	}
	hidden := core.HiddenFields{}
	for _, f := range sc.Fields {
		switch {
		case f.Private:
			hidden[f.Name] = struct{}{}
		case f.FieldType == "relation":
			target, err := d.schema(f.RelationTo)
			if err != nil {
				return nil, err
			}
			if target == nil {
				hidden[f.Name] = struct{}{}
			}
		}
	}
	hidden = hidden.WithRelations(sc.Fields)
	d.hidden[sc.Name] = hidden
	return hidden, nil
}

// deliveryOrdered reports whether delivery may sort or bound by col, which
// holds for created_at alone. The tenant index on every generated table holds
// created_at, so a page reads the rows it serves. A sort on any other column,
// updated_at included, sorts the tenant's whole table for each request, and
// delivery answers anyone, with offset, limit and bounds that each make a URL
// no cache holds. The authenticated content list keeps the wider set.
func deliveryOrdered(col string) bool {
	return col == "created_at"
}

// deliveryRange reports whether delivery admits the bound op on col: a bound
// on created_at, written filters[created_at][gte] and the like, with a
// datetime in any form a write accepts. The value goes to the store as
// written, which parses it the same way.
func deliveryRange(col, op, v string) bool {
	_, ok := db.ParseContentTime(v)
	return ok && deliveryOrdered(col) && slices.Contains(rangeOps, op)
}

// deliveryFilters admits a filter on id and on the column of each field
// delivery serves whose values it can check, with a value of that field's
// form, an operator the field's type takes, and a bound deliveryRange admits,
// and refuses everything else with the one answer an unknown field gets. A
// checked value goes to the query in the form its column compares, so no
// dialect sees a value its column cannot hold. lists holds the values of each
// in and nin. Each answer has one URL, so the filters[field][eq] spelling of
// an equality and a value given twice in one in or nin are refused too.
func deliveryFilters(sc *core.Schema, hidden core.HiddenFields, asked map[string]string, lists map[string][]string) (map[string]any, map[string]db.ListRange, []db.ListCondition, bool) {
	if len(asked) == 0 && len(lists) == 0 {
		return nil, nil, nil, true
	}
	columns := map[string]core.SchemaField{"id": {Name: "id", FieldType: "uid"}}
	for _, f := range sc.Fields {
		if hidden.Names(f.Name) || !deliveryFilterable(f) {
			continue
		}
		switch {
		case f.FieldType != "relation":
			columns[f.Name] = f
		case f.RelationType == core.RelBelongsTo || f.RelationType == "":
			columns[core.FKColumn(f.Name, f.RelationFKName)] = f
		}
	}
	out := make(map[string]any, len(asked))
	var (
		ranges map[string]db.ListRange
		conds  []db.ListCondition
	)
	// field answers the field of a served column that takes op.
	field := func(col, op string) (core.SchemaField, bool) {
		f, ok := columns[col]
		if !ok || hidden.Names(col) || (op != "eq" && !db.ListOperatorAllowed(f.FieldType, op)) {
			return core.SchemaField{}, false
		}
		return f, true
	}
	for key, v := range asked {
		col, op, hasOp := cutOperator(key)
		if !hasOp {
			col, op = key, "eq"
		}
		switch {
		case slices.Contains(rangeOps, op):
			if !deliveryRange(col, op, v) {
				return nil, nil, nil, false
			}
			if ranges == nil {
				ranges = map[string]db.ListRange{}
			}
			ranges[col] = withBound(ranges[col], op, v)
			continue
		case op == "eq":
			f, ok := field(col, op)
			if _, twice := out[col]; !ok || twice || hasOp {
				return nil, nil, nil, false
			}
			if out[col], ok = deliveryFilterValue(f, v); !ok {
				return nil, nil, nil, false
			}
			continue
		}
		f, ok := field(col, op)
		if !ok {
			return nil, nil, nil, false
		}
		switch op {
		case db.OpNotEqual:
			ok = deliveryConditionValue(f, v)
		case db.OpEmpty:
			ok = v == "true" || v == "false"
		default:
			ok = v != ""
		}
		if !ok {
			return nil, nil, nil, false
		}
		conds = append(conds, db.ListCondition{Column: col, Op: op, Values: []any{v}})
	}
	for key, vals := range lists {
		col, op, _ := cutOperator(key)
		f, ok := field(col, op)
		if !ok {
			return nil, nil, nil, false
		}
		values := make([]any, len(vals))
		for i, v := range vals {
			if !deliveryConditionValue(f, v) || slices.Contains(vals[:i], v) {
				return nil, nil, nil, false
			}
			values[i] = v
		}
		conds = append(conds, db.ListCondition{Column: col, Op: op, Values: values})
	}
	return out, ranges, conds, true
}

// deliveryConditionValue reports whether v is a value of f for ne, in and
// nin: a value deliveryFilterValue reads, and for a text field not the
// empty string, which empty asks about.
func deliveryConditionValue(f core.SchemaField, v string) bool {
	if _, ok := deliveryFilterValue(f, v); !ok {
		return false
	}
	return v != "" || !db.TextField(f.FieldType)
}

// cutOperator splits a filter key written field][op into the field and the
// operator.
func cutOperator(key string) (string, string, bool) {
	i := strings.LastIndex(key, "][")
	if i <= 0 {
		return "", "", false
	}
	return key[:i], key[i+2:], true
}

// deliveryFilterable reports whether delivery filters on a field of f's type,
// the types deliveryFilterValue reads.
func deliveryFilterable(f core.SchemaField) bool {
	switch f.FieldType {
	case "text", "slug", "email", "url", "uid", "relation", "integer", "decimal", "boolean", "date", "datetime":
		return true
	}
	return false
}

// deliveryFilterValue reads v as a value of f, in the forms the content API
// takes: a canonical UUID for an id or a relation, an integer, a decimal
// within the field's precision and scale, true or false, a date written
// 2006-01-02, and a datetime in any form a write accepts. Text, slug, email
// and URL fields take any value. A field of any other type is not filterable here.
func deliveryFilterValue(f core.SchemaField, v string) (any, bool) {
	switch f.FieldType {
	case "text", "slug", "email", "url":
		return v, true
	case "uid", "relation":
		id, err := uuid.Parse(v)
		return v, err == nil && id.String() == v
	case "integer":
		n, err := core.IntegerValue(v)
		return n, err == nil
	case "decimal":
		p, scale := core.DecimalSpec(f)
		text, err := core.DecimalValue(v, p, scale)
		return text, err == nil
	case "boolean":
		return v == "true", v == "true" || v == "false"
	case "date":
		_, err := time.Parse(time.DateOnly, v)
		return v, err == nil
	case "datetime":
		return db.ParseContentTime(v)
	}
	return nil, false
}

// deliveryPaths answers 400 and returns false unless every populate path
// walks only belongs_to relations delivery serves: each segment names a
// relation of the type the walk has reached, held on that type's entry, not
// hidden there, into a type delivery serves. A definition that cannot be read
// answers 503.
func (h *ContentHandler) deliveryPaths(w http.ResponseWriter, r *http.Request, d *deliveryReader, sc *core.Schema, paths []string) bool {
	served, err := d.servedPaths(sc, paths)
	if err != nil {
		storeError(w, r, err, "content delivery is unavailable")
		return false
	}
	if !served {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid query parameter: populate")
		return false
	}
	return true
}

// servedPaths reports whether every path walks only belongs_to relations
// delivery serves, as deliveryPaths describes.
func (d *deliveryReader) servedPaths(sc *core.Schema, paths []string) (bool, error) {
	for _, path := range paths {
		at := sc
		for _, seg := range strings.Split(path, ".") {
			hidden, err := d.hiddenFields(at)
			if err != nil {
				return false, err
			}
			f, ok := toOneRelation(at, seg)
			if !ok || hidden.Names(seg) {
				return false, nil
			}
			if at, err = d.schema(f.RelationTo); err != nil || at == nil {
				return false, err
			}
		}
	}
	return true, nil
}

// toOneRelation answers the belongs_to relation of sc named name.
func toOneRelation(sc *core.Schema, name string) (core.SchemaField, bool) {
	for _, f := range sc.Fields {
		if f.Name == name && f.FieldType == "relation" && (f.RelationType == core.RelBelongsTo || f.RelationType == "") {
			return f, true
		}
	}
	return core.SchemaField{}, false
}

// deliveryTarget resolves the schema a delivery request names, answering and
// returning false when it cannot be served: 404 for a request with no tenant
// and for a type delivery does not serve, 503 when a definition cannot be
// read.
func (h *ContentHandler) deliveryTarget(w http.ResponseWriter, r *http.Request, d *deliveryReader) (*core.Schema, core.HiddenFields, bool) {
	if core.TenantIDFromCtx(r.Context()) == "" {
		httpx.ErrorReq(w, r, http.StatusNotFound, "not found")
		return nil, nil, false
	}
	sc, err := d.schema(chi.URLParam(r, "schema"))
	if err == nil && sc == nil {
		httpx.ErrorReq(w, r, http.StatusNotFound, "not found")
		return nil, nil, false
	}
	var hidden core.HiddenFields
	if err == nil {
		hidden, err = d.hiddenFields(sc)
	}
	if err != nil {
		storeError(w, r, err, "content delivery is unavailable")
		return nil, nil, false
	}
	return sc, hidden, true
}

// deliveryBeforeRequest fires the BeforeRequest hook a content read fires.
func (h *ContentHandler) deliveryBeforeRequest(w http.ResponseWriter, r *http.Request, schema, method string) bool {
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

// deliveryPopulate resolves populate and depth over belongs_to relations
// only, each put to the delivery gate: a to-many relation, a target delivery
// does not serve and one a BeforeRequest hook refuses are left out, and a
// target it serves comes back with its own hidden fields left out and as null
// when it is not published. An answer a hook left a relation out of is not for
// a shared cache, because the hook can answer the next caller otherwise.
// A to-many relation would pull every entry it reaches, with no bound. A
// relation field the caller's mask hides on the items' own type is not read.
// A definition or a relation that cannot be read answers 503, never an
// answer with the relation left empty.
func (h *ContentHandler) deliveryPopulate(w http.ResponseWriter, r *http.Request, d *deliveryReader, sc *core.Schema, items []*domain.Content, cfg domain.PopulateConfig, hidden core.HiddenFields) bool {
	if cfg.IsEmpty() || len(items) == 0 {
		return true
	}
	related := h.relatedGate(r, sc.Name)
	var gateErr error
	gate := func(_ context.Context, f domain.SchemaField) (func(map[string]any) map[string]any, func(string) bool, bool, core.RowReach, bool) {
		if f.RelationType != core.RelBelongsTo && f.RelationType != "" {
			return nil, nil, false, core.RowReach{}, false
		}
		target, err := d.schema(f.RelationTo)
		if err != nil || target == nil {
			gateErr = errors.Join(gateErr, err)
			return nil, nil, false, core.RowReach{}, false
		}
		if !related(target.Name) {
			w.Header().Set(apimw.PrivateResponseHeader, "1")
			return nil, nil, false, core.RowReach{}, false
		}
		hidden, err := d.hiddenFields(target)
		if err != nil {
			gateErr = errors.Join(gateErr, err)
			return nil, nil, false, core.RowReach{}, false
		}
		return publishedOnly(hidden.Apply), hidden.Names, false, core.RowReach{All: true}, true
	}
	err := h.store.PopulateStrict(r.Context(), items, cfg, hidden.Names, gate)
	if gateErr == nil && errors.Is(err, db.ErrPopulateTooLarge) {
		httpx.ErrorReq(w, r, http.StatusBadRequest, populateTooLarge)
		return false
	}
	if err = errors.Join(gateErr, err); err != nil {
		storeError(w, r, err, "content delivery is unavailable")
		return false
	}
	return true
}

// deliveryLocalizer returns the localizer that serves locale on delivery,
// and nil when the request names no locale. A request that names one is
// answered 404 when no localizer is registered or the registered one does
// not serve delivery, and false is returned after answering.
func (h *ContentHandler) deliveryLocalizer(w http.ResponseWriter, r *http.Request, locale string) (core.DeliveryLocalizer, bool) {
	if locale == "" {
		return nil, true
	}
	var loc core.ContentLocalizer
	if h.localizer != nil {
		loc = h.localizer.ContentLocalizer()
	}
	dl, ok := loc.(core.DeliveryLocalizer)
	if !ok {
		httpx.ErrorReq(w, r, http.StatusNotFound, "not found")
		return nil, false
	}
	return dl, true
}

// deliveryLocalize serves a page of sc's entries in locale through loc, once
// for the page, an empty one included. A locale the tenant does not serve
// answers 404. A localizer error, a page that does not line up with the
// entries it was given, and a resolved locale that is not a language tag
// answer 503, logged here and never relayed. Each entry keeps its source row
// but for the fields deliveryLocalized takes from the localizer. The
// localizer gets copies of the rows, so one that writes into them cannot
// reach the row the guard starts from, and a context without the
// Accept-Language preference, so nothing it does can follow the header.
// Returns false after answering.
func (h *ContentHandler) deliveryLocalize(w http.ResponseWriter, r *http.Request, loc core.DeliveryLocalizer, locale string, sc *core.Schema, hidden core.HiddenFields, items []*domain.Content) bool {
	if loc == nil {
		return true
	}
	ids := make([]string, len(items))
	data := make([]map[string]any, len(items))
	for i, item := range items {
		ids[i] = item.ID.String()
		data[i] = deepCopyRow(item.Data)
	}
	ctx := core.WithContentLocale(r.Context(), "")
	out, resolved, served, err := loc.LocalizeDelivery(ctx, sc.Name, ids, locale, data)
	if err == nil && served && (len(out) != len(items) || len(resolved) != len(items)) {
		err = fmt.Errorf("localizer answered %d entries and %d locales for %d", len(out), len(resolved), len(items))
	}
	if err == nil && served {
		for _, tag := range resolved {
			if !core.ValidLocaleTag(tag) {
				err = fmt.Errorf("localizer resolved a locale that is not a language tag: %q", tag)
				break
			}
		}
	}
	if err != nil {
		slog.WarnContext(r.Context(), "delivery: localizer failed", "schema", sc.Name, "locale", locale, "err", err)
		httpx.ErrorReq(w, r, http.StatusServiceUnavailable, "localization unavailable")
		return false
	}
	if !served {
		httpx.ErrorReq(w, r, http.StatusNotFound, "not found")
		return false
	}
	for i, item := range items {
		item.Data = deliveryLocalized(sc, hidden, item.Data, out[i])
		item.ResolvedLocale = resolved[i]
	}
	return true
}

// deepCopyRow copies row and every map and slice of maps inside it, such as a
// populated related record, so nothing written into the copy reaches row.
// Every other value is shared, because a scalar cannot be written through.
func deepCopyRow(row map[string]any) map[string]any {
	if row == nil {
		return nil
	}
	out := make(map[string]any, len(row))
	for k, v := range row {
		out[k] = deepCopyValue(v)
	}
	return out
}

// deepCopyValue copies v when it is a map or a slice that can hold one, and
// returns it as is otherwise.
func deepCopyValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return deepCopyRow(t)
	case []map[string]any:
		out := make([]map[string]any, len(t))
		for i, m := range t {
			out[i] = deepCopyRow(m)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = deepCopyValue(e)
		}
		return out
	}
	return v
}

// deliveryLocalized copies row and lays over it, from localized, each field
// sc marks localized that is not a system field, not a relation and not
// hidden from delivery, and nothing else. A localizer answers whole rows, and
// a translation can carry keys the type never marked: a status, a foreign key
// column, a private field or a key the type does not have. A marked field the
// localizer left out keeps its source value.
func deliveryLocalized(sc *core.Schema, hidden core.HiddenFields, row, localized map[string]any) map[string]any {
	out := make(map[string]any, len(row))
	maps.Copy(out, row)
	for _, f := range sc.Fields {
		if !f.Localized || f.System || f.FieldType == "relation" || hidden.Names(f.Name) {
			continue
		}
		if v, ok := localized[f.Name]; ok {
			out[f.Name] = v
		}
	}
	return out
}

// DeliveryList serves the published entries of a type its tenant marked for
// public delivery.
// GET /api/v1/delivery/{schema}
func (h *ContentHandler) DeliveryList(w http.ResponseWriter, r *http.Request) {
	q, ok := parseDeliveryQuery(w, r, true)
	if !ok {
		return
	}
	d := h.deliveryReader(r.Context())
	sc, hidden, ok := h.deliveryTarget(w, r, d)
	if !ok {
		return
	}
	filters, ranges, conds, ok := deliveryFilters(sc, hidden, q.filters, q.lists)
	if !ok {
		httpx.ErrorReq(w, r, http.StatusBadRequest, deliveryFiltersRefused)
		return
	}
	if q.sort.Column != "" {
		if !deliveryOrdered(q.sort.Column) {
			httpx.ErrorReq(w, r, http.StatusBadRequest, deliverySortRefused)
			return
		}
	}
	if !h.deliveryPaths(w, r, d, sc, q.populate.Paths) {
		return
	}
	fields, ok := resolveFields(sc, hidden, q.fields)
	if !ok {
		httpx.ErrorReq(w, r, http.StatusBadRequest, fieldsRefused)
		return
	}
	loc, ok := h.deliveryLocalizer(w, r, q.locale)
	if !ok {
		return
	}
	if !h.deliveryBeforeRequest(w, r, sc.Name, "list") {
		return
	}
	items, err := h.store.ListPage(r.Context(), sc.Name, db.ListQuery{
		Limit: q.limit, Offset: q.offset, Filters: filters, Ranges: ranges, Conditions: conds, Sort: q.sort,
		Rows: core.RowReach{All: true},
	})
	if err != nil {
		storeError(w, r, err, "failed to list content")
		return
	}
	if !h.deliveryPopulate(w, r, d, sc, items, q.populate, hidden) {
		return
	}
	if !h.deliveryLocalize(w, r, loc, q.locale, sc, hidden, items) {
		return
	}
	for _, item := range items {
		item.Data = hidden.Apply(item.Data)
		h.runAfterResponse(r, sc.Name, "list", item.Data)
		item.Data = fields.apply(item.Data)
	}
	respond(w, http.StatusOK, items)
}

// DeliveryGet serves one published entry of a type its tenant marked for
// public delivery. An entry that is not published, and an id not written in
// its canonical form, answer what a missing one does, so an entry has one
// URL.
// GET /api/v1/delivery/{schema}/{id}
func (h *ContentHandler) DeliveryGet(w http.ResponseWriter, r *http.Request) {
	q, ok := parseDeliveryQuery(w, r, false)
	if !ok {
		return
	}
	d := h.deliveryReader(r.Context())
	sc, hidden, ok := h.deliveryTarget(w, r, d)
	if !ok {
		return
	}
	raw := chi.URLParam(r, "id")
	id, err := uuid.Parse(raw)
	if err != nil || id.String() != raw {
		httpx.ErrorReq(w, r, http.StatusNotFound, "not found")
		return
	}
	if !h.deliveryPaths(w, r, d, sc, q.populate.Paths) {
		return
	}
	fields, ok := resolveFields(sc, hidden, q.fields)
	if !ok {
		httpx.ErrorReq(w, r, http.StatusBadRequest, fieldsRefused)
		return
	}
	loc, ok := h.deliveryLocalizer(w, r, q.locale)
	if !ok {
		return
	}
	if !h.deliveryBeforeRequest(w, r, sc.Name, "get") {
		return
	}
	item, err := h.store.GetByID(r.Context(), sc.Name, id)
	if err == nil && !isPublished(item.Data) {
		err = domain.ErrNotFound
	}
	if err != nil {
		if httpStatus(err) == http.StatusNotFound {
			httpx.ErrorReq(w, r, http.StatusNotFound, "not found")
			return
		}
		storeError(w, r, err, "failed to get content")
		return
	}
	items := []*domain.Content{item}
	if !h.deliveryPopulate(w, r, d, sc, items, q.populate, hidden) {
		return
	}
	if !h.deliveryLocalize(w, r, loc, q.locale, sc, hidden, items) {
		return
	}
	item.Data = hidden.Apply(item.Data)
	h.runAfterResponse(r, sc.Name, "get", item.Data)
	item.Data = fields.apply(item.Data)
	respond(w, http.StatusOK, item)
}
