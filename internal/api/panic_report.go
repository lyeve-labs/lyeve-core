package api

import (
	"net/http"
	"runtime/debug"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/lyeve-labs/lyeve-core/internal/panicreport"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// recoverPanics logs and reports a panic raised below it and answers 500. When
// the answer has started, a 500 can no longer be sent, and returning would end
// the answer as a whole one. It then raises http.ErrAbortHandler, so the client
// gets a cut connection and never takes half an answer for all of it. So does a
// client that asked for an upgrade, which Recoverer sends no 500.
func recoverPanics(next http.Handler) http.Handler {
	reported := reportPanics(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		panicked, started := false, false
		middleware.Recoverer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rv := recover(); rv != nil {
					// Read before Recoverer writes its 500.
					panicked, started = true, ww.Status() != 0
					panic(rv)
				}
			}()
			reported.ServeHTTP(w, r)
		})).ServeHTTP(ww, r)
		if panicked && (started || ww.Status() == 0) {
			panic(http.ErrAbortHandler)
		}
	})
}

// reportPanics hands a panic raised below it to the panic reporter and raises
// it again, so recoverPanics above still logs it and answers. A plugin
// handler's panic passes through it like the engine's own.
//
// The report names the route pattern, never the path, which can carry a
// token, and nothing of the request's body, headers or query. The tenant is
// read from the slot the access logger installs, because the request this
// frame holds was made before tenancy was resolved. http.ErrAbortHandler is
// how a handler ends a response early on purpose, so it is passed on
// unreported.
func reportPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			rv := recover()
			if rv == nil {
				return
			}
			if rv != http.ErrAbortHandler { //nolint:errorlint // recover returns the value panic was given, never a wrapped error
				p := panicreport.Panic{
					TenantID: core.TenantSlotFrom(r.Context()).Get(),
					Method:   r.Method,
					Value:    rv,
					Stack:    debug.Stack(),
				}
				if rctx := chi.RouteContext(r.Context()); rctx != nil {
					p.Route = rctx.RoutePattern()
				}
				panicreport.Report(p)
			}
			panic(rv)
		}()
		next.ServeHTTP(w, r)
	})
}
