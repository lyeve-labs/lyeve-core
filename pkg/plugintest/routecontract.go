package plugintest

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// knownMethods are the methods the engine's router mounts. A declaration
// naming anything else is never reached, and the route silently does not
// exist.
var knownMethods = map[string]bool{
	http.MethodGet: true, http.MethodHead: true, http.MethodPost: true,
	http.MethodPut: true, http.MethodPatch: true, http.MethodDelete: true,
	http.MethodOptions: true,
}

var knownGroups = map[core.RouteGroup]bool{
	core.GroupPublic: true, core.GroupAuth: true,
	core.GroupAdmin: true, core.GroupSuperAdmin: true,
}

// defaultMaxBodyBytes is what MAX_BODY_BYTES is when an operator sets nothing.
const defaultMaxBodyBytes = 10 << 20

// AssertRouteContract checks every invariant a plugin's route declarations must
// hold for the engine to mount them as the plugin intends.
//
// It reads the declarations rather than serving them. What a handler answers
// depends on middleware the engine mounts ahead of it, so a handler exercised
// on its own proves nothing about the route. What the declaration says is the
// whole of the plugin's side of the contract, and every rule below is one
// RouteDecl's own documentation states.
func AssertRouteContract(t T, pluginName string, routes []core.RouteDecl) {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}
	if len(routes) == 0 {
		t.Errorf("%s declares no routes; a plugin that serves none should not assert a route contract", pluginName)
		return
	}

	seen := map[string]string{}
	for _, r := range routes {
		where := fmt.Sprintf("%s: %s %s", pluginName, r.Method, r.Pattern)

		if r.Handler == nil {
			t.Errorf("%s has a nil handler, which panics on the first request", where)
		}
		if !knownMethods[r.Method] {
			t.Errorf("%s names a method the router does not mount, so the route does not exist", where)
		}
		if !knownGroups[r.Group] {
			t.Errorf("%s declares group %q, which is not one the engine gates on", where, r.Group)
		}
		if msg := patternFault(r.Pattern); msg != "" {
			t.Errorf("%s: %s", where, msg)
		}

		// The outermost body guard runs before routing and matches paths, so
		// it holds a pattern with a parameter to the global limit. A plugin
		// declaring more is publishing a size it cannot receive.
		if r.MaxBodyBytes > defaultMaxBodyBytes && strings.Contains(r.Pattern, "{") {
			t.Errorf("%s declares a MaxBodyBytes over the engine's global limit of %d on a pattern with a parameter, so the engine refuses the rest", where, defaultMaxBodyBytes)
		}

		// SelfScoping exempts a route from the rule that a public request names
		// its tenant by Host and nothing else. On any other group the tenant
		// comes from the caller's claims, so the flag exempts nothing and
		// reads as a claim about isolation that is not being made.
		if r.SelfScoping && r.Group != core.GroupPublic {
			t.Errorf("%s sets SelfScoping on a %s route; the flag only relaxes the public-route Host rule", where, r.Group)
		}

		// The engine asks TenantOf only on a self-scoping public route under
		// /api/v1, and refuses every request to a route that declares it
		// anywhere it did not ask.
		if r.TenantOf != nil && (!r.SelfScoping || r.Group != core.GroupPublic || !strings.HasPrefix(r.Pattern, "/api/v1/")) {
			t.Errorf("%s declares TenantOf outside a SelfScoping public route under /api/v1; the engine never asks it there", where)
		}

		// Only the authenticated group reads a declared scope, and a value
		// the engine cannot read closes the route to every key short of the
		// full wildcard. Either reads as a working declaration and is not.
		if r.Scope != "" {
			if r.Group != core.GroupAuth {
				t.Errorf("%s declares scope %q on a %s route; only authenticated routes read a declared scope", where, r.Scope, r.Group)
			} else if _, ok := core.ParseScope(r.Scope); !ok {
				t.Errorf("%s declares scope %q, which is not resource:action; only a key granted everything would reach it", where, r.Scope)
			}
		}

		// The public limiter wraps public routes only, and a bucket with no
		// rate or no burst refuses traffic instead of pacing it. The engine
		// skips either declaration, so the route keeps a limit the plugin
		// did not ask for.
		if rl := r.RateLimit; rl != nil {
			if r.Group != core.GroupPublic {
				t.Errorf("%s declares a rate limit on a %s route; the public limiter wraps only public routes, so the limit is ignored", where, r.Group)
			}
			if rl.Rate <= 0 || rl.Burst <= 0 {
				t.Errorf("%s declares a rate limit of %v requests a second with a burst of %d; both must be positive, or the limit is ignored", where, rl.Rate, rl.Burst)
			}
		}

		if r.Doc != nil {
			for _, msg := range docFaults(r.Pattern, r.Doc) {
				t.Errorf("%s: %s", where, msg)
			}
		}

		if err := core.ValidateAdminGrants([]core.RouteDecl{r}, routes...); err != nil {
			t.Errorf("%s: %v", where, err)
		}

		key := r.Method + " " + r.Pattern
		if prev, dup := seen[key]; dup {
			t.Errorf("%s is declared twice (%s); the second registration is unreachable", where, prev)
		}
		seen[key] = where
	}
}

// RequireNoSessionOnlyGrants fails for every route declaration whose admin
// grant names something outside the catalog, or sits on a route that
// core.SessionOnlyAdminPatterns covers or a declaration in routes marks
// SessionOnly. A plugin's route test calls it so a grant that would stop the
// admin router from building fails in the plugin's own suite first.
// AssertRouteContract runs the same check.
func RequireNoSessionOnlyGrants(t T, routes []core.RouteDecl) {
	t.Helper()
	for _, r := range routes {
		if err := core.ValidateAdminGrants([]core.RouteDecl{r}, routes...); err != nil {
			t.Errorf("%v", err)
		}
	}
}

// paramLocations are the places OpenAPI lets a parameter live.
var paramLocations = map[string]bool{"path": true, "query": true, "header": true, "cookie": true}

// docFaults reports what in a route's Doc would publish a document a client
// cannot use: a parameter in no place OpenAPI knows, a path parameter the
// pattern does not hold, a response under a number that is not an HTTP
// status, a response media type the document leaves out, lists twice or
// has no success response to put on, or an effect the document leaves out.
func docFaults(pattern string, d *core.RouteDoc) []string {
	segments := map[string]bool{}
	for _, seg := range strings.Split(pattern, "/") {
		if len(seg) > 2 && seg[0] == '{' && seg[len(seg)-1] == '}' {
			name, _, _ := strings.Cut(seg[1:len(seg)-1], ":")
			segments[name] = true
		}
	}
	var out []string
	for _, p := range d.Params {
		switch {
		case p.Name == "":
			out = append(out, "documents a parameter with no name")
		case !paramLocations[p.In]:
			out = append(out, fmt.Sprintf("documents parameter %q in %q, which is not path, query, header or cookie", p.Name, p.In))
		case p.In == "path" && !segments[p.Name]:
			out = append(out, fmt.Sprintf("documents path parameter %q, which the pattern does not hold", p.Name))
		}
	}
	for status := range d.Responses {
		if status < 100 || status > 599 {
			out = append(out, fmt.Sprintf("documents a response under %d, which is not an HTTP status", status))
		}
	}
	seen := map[string]bool{}
	for _, mt := range d.ResponseMediaTypes {
		bare, ok := core.ParseResponseMediaType(mt.MediaType)
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("documents response media type %q, which is not type/subtype, so the document leaves it out", mt.MediaType))
		case seen[bare]:
			out = append(out, fmt.Sprintf("documents response media type %s twice", bare))
		}
		seen[bare] = true
	}
	if len(d.ResponseMediaTypes) > 0 && !documentsASuccessBody(d.Responses) {
		out = append(out, "documents response media types, and none of its responses is a success that carries a body, so the document shows them nowhere")
	}
	if d.Effect != "" && !d.Effect.Valid() {
		out = append(out, fmt.Sprintf("documents effect %q, which is not read, draft, write, delete or outbound, so the document leaves it out", d.Effect))
	}
	sort.Strings(out)
	return out
}

// RequireRouteDescriptions holds a plugin's count of undescribed routes to
// undescribed. A route is described when its Doc names an operation id and
// one of the five effects, which is what a client or a model needs to call it
// by name and to know whether it changes data. Above the count a route was
// added without a description. Below it the count has to come down to the
// new number, so it only falls. Two routes sharing an operation id fail too,
// because the document keeps the id on the first and drops it from the other.
func RequireRouteDescriptions(t T, routes []core.RouteDecl, undescribed int) {
	t.Helper()
	owner := map[string]string{}
	var missing []string
	for _, r := range routes {
		route := r.Method + " " + r.Pattern
		var d core.RouteDoc
		if r.Doc != nil {
			d = *r.Doc
		}
		if d.OperationID != "" {
			if first, taken := owner[d.OperationID]; taken {
				t.Errorf("%s and %s share the operation id %q", first, route, d.OperationID)
			}
			owner[d.OperationID] = route
		}
		if d.OperationID == "" || !d.Effect.Valid() {
			missing = append(missing, route)
		}
	}
	switch {
	case len(missing) > undescribed:
		t.Errorf("%d routes have no operation id or no effect, more than the %d allowed. Describe the new ones among: %s", len(missing), undescribed, strings.Join(missing, ", "))
	case len(missing) < undescribed:
		t.Errorf("%d routes have no operation id or no effect, fewer than the %d allowed. Lower the count to %d", len(missing), undescribed, len(missing))
	}
}

// documentsASuccessBody reports whether a Doc's responses hold a 2xx that
// carries a body, the statuses its response media types describe. A Doc that
// names no response is documented as a 200.
func documentsASuccessBody(responses map[int]string) bool {
	if len(responses) == 0 {
		return true
	}
	for status := range responses {
		if status >= 200 && status <= 299 && status != http.StatusNoContent && status != http.StatusResetContent {
			return true
		}
	}
	return false
}

// patternFault reports why a pattern is not one the router can mount, or "".
func patternFault(p string) string {
	switch {
	case p == "":
		return "the pattern is empty"
	case !strings.HasPrefix(p, "/"):
		return "the pattern does not start with /, so it is relative to nothing"
	case strings.Contains(p, "//"):
		return "the pattern holds an empty segment"
	case strings.Count(p, "{") != strings.Count(p, "}"):
		return "the pattern's braces are unbalanced"
	}
	for _, seg := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if strings.HasPrefix(seg, "{") && (len(seg) < 3 || !strings.HasSuffix(seg, "}")) {
			return fmt.Sprintf("segment %q is not a usable parameter", seg)
		}
	}
	return ""
}

// RoutePatterns returns the declared patterns, sorted and deduplicated. For a
// test that wants to state the surface a plugin serves rather than check it.
func RoutePatterns(routes []core.RouteDecl) []string {
	set := map[string]bool{}
	for _, r := range routes {
		set[r.Pattern] = true
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
