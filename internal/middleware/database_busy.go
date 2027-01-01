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

// writeBoundMargin is how far inside the listener's write timeout a write
// request's work is ended when none of it has committed. The rollback and the
// refusal then go out before the listener's own bound, which is where a
// client or a proxy tuned to it stops waiting.
const writeBoundMargin = 2 * time.Second

// writeAnswerMargin is how long past that point the response may still be
// written. A canceled statement returns once the database acknowledges the
// cancel, and on a server whose log is stalled that takes seconds, not
// milliseconds. Without the margin the listener would cut the refusal it is
// waiting to send.
const writeAnswerMargin = 5 * time.Second

// DatabaseBusy bounds how long a request waits for a database connection, at
// db.AcquireWaitLimit, and answers a request the pool refused the same way on
// every route: 503, Retry-After and the DATABASE_BUSY code.
//
// A write request served by a listener with a write timeout is also bounded
// in time. Past that timeout the listener cuts the response and not the work,
// so a write that commits late reaches its client as a dropped connection, and
// a client that retries writes it twice. The request's work therefore ends
// writeBoundMargin inside the timeout while nothing has committed, and is
// answered the same way as a refused connection, which a client may retry
// because nothing was stored. A commit that starts before that point lifts
// the bound: the commit finishes and its answer gets the listener's whole
// write timeout from the moment it is written. A handler that moves its own
// write deadline, as a streaming export does, sets its own terms and lifts the
// bound too.
//
// Handlers report a failed store call in many ways, and some write 500 or a
// code of their own. When the pool refused this request or its bound ended
// the work, and its handler then answers with a server error, that is the
// cause, so this middleware writes the busy answer in its place and drops the
// handler's body. A handler whose request has stored something by then keeps
// its own answer with engine.AcquireScope.KeepAnswer.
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
			var wb *engine.WriteBound
			if timeout := listenerWriteTimeout(r); timeout > 0 && isWrite(r.Method) {
				rc := http.NewResponseController(w)
				work := max(timeout-writeBoundMargin, timeout/2)
				ctx, wb = engine.WithWriteBound(ctx, work, timeout, rc.SetWriteDeadline)
				defer wb.End()
				_ = rc.SetWriteDeadline(time.Now().Add(work + writeAnswerMargin)) // err suppressed: the answer then keeps the listener's deadline, which still lies past the bound
			}
			r = r.WithContext(ctx)
			bw := &busyWriter{ResponseWriter: w, r: r, scope: scope, bound: wb}
			next.ServeHTTP(bw, r)
			// A handler that returns without answering after its work was
			// ended would otherwise send an empty 200.
			if !bw.wroteHeader && wb.Cut() {
				bw.WriteHeader(http.StatusServiceUnavailable)
			}
		})
	}
}

// listenerWriteTimeout is the write timeout of the server the request came
// in on, or zero when it has none.
func listenerWriteTimeout(r *http.Request) time.Duration {
	srv, _ := r.Context().Value(http.ServerContextKey).(*http.Server)
	if srv == nil {
		return 0
	}
	return srv.WriteTimeout
}

func isWrite(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// busyWriter swaps a server error for the busy answer when the request's
// acquire was refused or its write bound ended the work.
type busyWriter struct {
	http.ResponseWriter
	r           *http.Request
	scope       *engine.AcquireScope
	bound       *engine.WriteBound
	wroteHeader bool
	replaced    bool
}

func (b *busyWriter) WriteHeader(status int) {
	if b.wroteHeader || status < http.StatusOK {
		b.ResponseWriter.WriteHeader(status)
		return
	}
	b.wroteHeader = true
	if status >= http.StatusInternalServerError && !b.scope.AnswerKept() && (b.scope.Refused() || b.bound.Cut()) {
		b.replaced = true
		// The router's locale middleware runs inside this one, so the
		// answer resolves the caller's language itself.
		loc := i18n.Resolve(i18n.ParseAcceptLanguage(b.r.Header.Get("Accept-Language")), supportedLocales)
		httpx.DatabaseBusy(b.ResponseWriter, b.r.WithContext(i18n.WithLocale(b.r.Context(), loc)))
		return
	}
	b.bound.Answering()
	b.ResponseWriter.WriteHeader(status)
}

// SetWriteDeadline is reached through http.ResponseController by a handler
// that sets its own write deadline. That handler owns how long its response
// takes, so the request's write bound no longer applies.
func (b *busyWriter) SetWriteDeadline(deadline time.Time) error {
	b.bound.Release()
	return http.NewResponseController(b.ResponseWriter).SetWriteDeadline(deadline)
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
