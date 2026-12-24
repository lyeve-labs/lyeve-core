package middleware

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/i18n"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// DatabaseBusy bounds how long a request waits for a database connection, at
// db.AcquireWaitLimit, and answers a request the pool refused the same way on
// every route: 503, Retry-After and the DATABASE_BUSY code.
//
// Handlers report a failed store call in many ways, and some write 500 or a
// code of their own. When the pool refused this request and its handler then
// answers with a server error, the refusal is the cause, so this middleware
// writes the busy answer in its place and drops the handler's body.
func DatabaseBusy(next http.Handler) http.Handler {
	return databaseBusy(db.AcquireWaitLimit)(next)
}

func databaseBusy(bound time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, scope := engine.WithAcquireScope(r.Context(), bound)
			// Work the handler leaves running, on a context it derived
			// with context.WithoutCancel, outlives the answer. It is
			// neither bounded by the request's terms nor refused for the
			// request's refusal.
			defer scope.End()
			r = r.WithContext(ctx)
			next.ServeHTTP(&busyWriter{ResponseWriter: w, r: r, scope: scope}, r)
		})
	}
}

// busyWriter swaps a server error for the busy answer when the request's
// acquire was refused.
type busyWriter struct {
	http.ResponseWriter
	r           *http.Request
	scope       *engine.AcquireScope
	wroteHeader bool
	replaced    bool
}

func (b *busyWriter) WriteHeader(status int) {
	if b.wroteHeader || status < http.StatusOK {
		b.ResponseWriter.WriteHeader(status)
		return
	}
	b.wroteHeader = true
	if status >= http.StatusInternalServerError && b.scope.Refused() {
		b.replaced = true
		// The router's locale middleware runs inside this one, so the
		// answer resolves the caller's language itself.
		loc := i18n.Resolve(i18n.ParseAcceptLanguage(b.r.Header.Get("Accept-Language")), supportedLocales)
		httpx.DatabaseBusy(b.ResponseWriter, b.r.WithContext(i18n.WithLocale(b.r.Context(), loc)))
		return
	}
	b.ResponseWriter.WriteHeader(status)
}

func (b *busyWriter) Write(p []byte) (int, error) {
	if !b.wroteHeader {
		b.WriteHeader(http.StatusOK)
	}
	if b.replaced {
		return len(p), nil
	}
	return b.ResponseWriter.Write(p)
}

// ReadFrom keeps io.Copy into the response on the writer's own path, so a
// replaced body is dropped there too.
func (b *busyWriter) ReadFrom(src io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{b}, src)
}

func (b *busyWriter) Flush() {
	if b.replaced {
		return
	}
	if !b.wroteHeader {
		b.WriteHeader(http.StatusOK)
	}
	_ = http.NewResponseController(b.ResponseWriter).Flush() // err suppressed: a writer that cannot flush streams unflushed
}

func (b *busyWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(b.ResponseWriter).Hijack()
}

func (b *busyWriter) Unwrap() http.ResponseWriter { return b.ResponseWriter }
