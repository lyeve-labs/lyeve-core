package api

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/logging"
	"github.com/lyeve-labs/lyeve-core/internal/middleware"
	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// DSARHandler serves GDPR Data Subject Access Request endpoints.
// Mounted on the admin router under /api/admin/gdpr/.
type DSARHandler struct {
	// auditLog is an optional audit-log writer. When non-nil, DSAR
	// operations are recorded in the audit trail. May be nil when no audit
	// writer is wired.
	auditLog compliance.DSARAuditWriter

	// tenants enumerates the install's tenants, and tenantScope binds a
	// context to one of them. Both nil on a single-tenant install, where a
	// cross-tenant export is refused rather than quietly answered from one
	// tenant.
	tenants     compliance.TenantLister
	tenantScope compliance.TenantScopeFunc

	// sweepSlots bounds how many tenants every cross-tenant export in the
	// process reads at once. Nil reads one at a time.
	sweepSlots *compliance.TenantSlots

	// exportRunLimit bounds one cross-tenant export, exportRunLimit unless a
	// test sets a shorter one.
	exportRunLimit time.Duration
}

// NewDSARHandler constructs a DSARHandler. Every argument may be nil.
func NewDSARHandler(
	auditLog compliance.DSARAuditWriter,
	tenants compliance.TenantLister,
	tenantScope compliance.TenantScopeFunc,
	sweepSlots *compliance.TenantSlots,
) *DSARHandler {
	return &DSARHandler{
		auditLog:       auditLog,
		tenants:        tenants,
		tenantScope:    tenantScope,
		sweepSlots:     sweepSlots,
		exportRunLimit: exportRunLimit,
	}
}

// The 320-character ceiling on both identifiers is the longest address RFC 5321
// allows, 64 for the local part plus 1 for the separator plus 255 for the
// domain. A data subject is named by an address or an id, so nothing longer can
// identify one.
//
// The bound is not cosmetic. An unbounded identifier is compared against columns
// narrower than itself, and SQL Server refuses the comparison outright rather
// than reporting no match, so an unbounded identifier would fail every eraser
// with a 5xx for input that could never have matched a row.

const errNotASubject = "identifier must be an email address, an account id or an IP address"

// namesASubject reports whether the identifier is an email address, an
// account id or an IP address, the keys the erasers look a subject up by.
// The free-text erasers redact every standalone match of the identifier, some
// of them in every tenant, so a bare word such as a first name would be
// redacted wherever it appears, in the records of people who never asked.
func namesASubject(identifier string) bool {
	if _, err := uuid.Parse(identifier); err == nil {
		return true
	}
	if net.ParseIP(identifier) != nil {
		return true
	}
	at := strings.LastIndexByte(identifier, '@')
	return at > 0 && at < len(identifier)-1
}

// ExportRequest is the JSON body for POST /api/admin/gdpr/export.
type ExportRequest struct {
	Identifier string `json:"identifier" validate:"required,min=1,max=320"`

	// AllTenants sweeps every tenant instead of the one the request resolves
	// to. It has to be asked for. A super_admin carries no tenant claim, so
	// without this flag an unscoped request would sweep every tenant by default
	// and a forgotten header would read as a request for everyone's data.
	//
	// The bundle comes back keyed by tenant and is never merged flat: the same
	// identifier can name different people in two tenants, so a merged bundle
	// hands one controller another person's records.
	AllTenants bool `json:"all_tenants"`
}

// erasureRunLimit bounds one admin erasure. A scan of five million rows
// takes about a minute on the slowest dialect, and a run makes several, so
// fifteen minutes leaves room for the largest tenant while still ending a
// run that is stuck rather than slow.
const erasureRunLimit = 15 * time.Minute

// exportRunLimit bounds one cross-tenant export. A sweep only reads, so
// ending one loses nothing and the caller can ask again. Over about 400
// tenants one at a time it took 28 seconds, so five minutes ends a sweep that
// is stuck rather than slow, before it holds its share of the pool for good.
const exportRunLimit = 5 * time.Minute

// exportAnswerWindow is how long a cross-tenant export's answer may take to
// write once its sweep ends: the write timeout of the listener the request
// came in on. A request that names no listener, or one with no timeout, gets
// the 30 seconds the engine's admin listener allows.
func exportAnswerWindow(r *http.Request) time.Duration {
	if srv, ok := r.Context().Value(http.ServerContextKey).(*http.Server); ok && srv.WriteTimeout > 0 {
		return srv.WriteTimeout
	}
	return 30 * time.Second
}

// EraseRequest is the JSON body for POST /api/admin/gdpr/erase.
type EraseRequest struct {
	Identifier string `json:"identifier" validate:"required,min=1,max=320"`
}

// Export produces a portable PII bundle for the given data subject.
// POST /api/admin/gdpr/export
// Body: {"identifier": "..."}
// Auth: super_admin.
func (h *DSARHandler) Export(w http.ResponseWriter, r *http.Request) {
	var body ExportRequest
	if _, err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid JSON body")
		return
	}
	body.Identifier = strings.TrimSpace(body.Identifier)
	if !httpx.ValidateOrRespond(w, &body) {
		return
	}
	if middleware.ContainsNullOrControl(body.Identifier) {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "identifier contains invalid characters")
		return
	}
	if !namesASubject(body.Identifier) {
		httpx.ErrorReq(w, r, http.StatusUnprocessableEntity, errNotASubject)
		return
	}

	var result *compliance.SubjectExportResult
	var err error

	if body.AllTenants {
		if h.tenants == nil || h.tenantScope == nil {
			// Refuse rather than answer from one tenant: a caller who asked for
			// every tenant must never silently receive one.
			httpx.ErrorReq(w, r, http.StatusBadRequest,
				"cross-tenant export is not available on this engine")
			return
		}
		var tenants []string
		tenants, err = h.tenants(r.Context())
		if err != nil {
			httpx.StoreError(w, r, err, "could not enumerate tenants")
			return
		}
		// A sweep over many tenants can take longer than the listener's write
		// timeout, which does not cancel the request, so the sweep would run
		// on and its answer would be lost. This response's write deadline
		// moves out by the run limit, which ends the sweep, plus the
		// listener's own write timeout to write the bundle. A client that
		// stops reading cannot hold the connection past it, and a client that
		// leaves still stops the sweep, because it runs under the request's
		// context.
		deadline := time.Now().Add(h.exportRunLimit + exportAnswerWindow(r))
		if err := http.NewResponseController(w).SetWriteDeadline(deadline); err != nil {
			slog.WarnContext(r.Context(), "cross-tenant export answer keeps the listener write timeout", "err", err)
		}
		ctx, cancel := context.WithTimeout(r.Context(), h.exportRunLimit)
		defer cancel()
		result, err = compliance.RunSubjectExportAcrossTenantsConcurrently(
			ctx, body.Identifier, tenants, h.tenantScope, h.sweepSlots)
	} else {
		result, err = compliance.RunSubjectExport(r.Context(), body.Identifier)
	}
	// Without the subject's addresses no exporter can list what the erasure
	// would reach, so nothing is exported, as nothing is erased.
	if errors.Is(err, compliance.ErrSubjectAddressesUnresolved) {
		httpx.ErrorReq(w, r, http.StatusServiceUnavailable,
			"the subject's addresses could not be read; export was not attempted")
		return
	}
	if err != nil {
		httpx.StoreError(w, r, err, "export failed")
		return
	}

	// A cross-tenant export reads every tenant's data for one identifier, so
	// the audit entry has to say that it happened and what it reached.
	action := "gdpr.export"
	if body.AllTenants {
		action = "gdpr.export.all_tenants"
		// The line names other tenants, so it is logged with no tenant and
		// only an operator reading the whole log sees it.
		slog.WarnContext(logging.WithoutTenant(r.Context()), "cross-tenant DSAR export",
			"tenants_requested", result.Scope.Requested,
			"tenants_covered", result.Scope.Covered,
			"matched_tenants", result.MatchedTenants,
		)
	}
	h.writeAudit(r, action, "gdpr_dsar", compliance.SubjectDigest(body.Identifier))

	httpx.JSON(w, http.StatusOK, result)
}

// EraseResponse is the JSON response for POST /api/admin/gdpr/erase.
//
// Complete is true only when every eraser ran and succeeded. Otherwise Failed
// names each eraser that failed or never ran, and the account is among them:
// the erasure signs the subject out and locks the account first, and
// anonymizes it only once every other eraser has succeeded. Repeating the
// request runs every eraser again and finishes the erasure. When a legal hold
// covers another account that holds one of the subject's addresses, rows under
// it are kept and the account is left the same way, and the repeat finishes
// once that hold has ended. AwaitsHold says that this is all the erasure waits
// for. It stays false when an eraser failed too, because that one has a cause
// to fix and a repeat to run now. Complete is also false when another account
// of the same tenant holds one of the addresses: rows under it are kept,
// because they cannot be told apart from that account's data.
//
// Warnings says what an eraser left for a person to check, such as rows whose
// owner it could not read, or that an earlier request may have kept some: the
// account is erased already, a run before this one did not finish, or no
// account holds the address. One alone does not make Complete false, because
// the erasure cannot tell whose rows those are, or whether that request left
// any.
type EraseResponse struct {
	Identifier string   `json:"identifier"`
	TotalRows  int64    `json:"total_rows"`
	Complete   bool     `json:"complete"`
	Failed     []string `json:"failed,omitempty"`
	Errors     []string `json:"errors"`
	Warnings   []string `json:"warnings,omitempty"`
	AwaitsHold bool     `json:"awaits_hold,omitempty"`
	// Holds names the active legal holds that stopped the erasure. Non-empty
	// means nothing was erased: a zero row count on its own reads as "there
	// was nothing to erase", which is the opposite of what happened.
	Holds []compliance.HoldRef `json:"holds,omitempty"`
}

// Erase removes or anonymizes PII for the given data subject.
// POST /api/admin/gdpr/erase
// Body: {"identifier": "..."}
// Auth: super_admin.
func (h *DSARHandler) Erase(w http.ResponseWriter, r *http.Request) {
	var body EraseRequest
	if _, err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid JSON body")
		return
	}
	body.Identifier = strings.TrimSpace(body.Identifier)
	if !httpx.ValidateOrRespond(w, &body) {
		return
	}

	if middleware.ContainsNullOrControl(body.Identifier) {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "identifier contains invalid characters")
		return
	}
	if !namesASubject(body.Identifier) {
		httpx.ErrorReq(w, r, http.StatusUnprocessableEntity, errNotASubject)
		return
	}

	// A large tenant can take longer to erase than the listener's write
	// timeout, and past it the answer is lost although the run finishes, so
	// this response alone has no write deadline. A failure to clear it is
	// logged rather than refused, because the erasure itself is unaffected.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
		slog.WarnContext(r.Context(), "erasure answer keeps the listener write timeout", "err", err)
	}
	// Erasure commits as it goes, so a caller or proxy that gives up must not
	// stop a run partway. The run keeps the request's values and ignores its
	// cancellation. The bound exists because nothing else ends the run now: a
	// call stuck on a lock or a dead peer would hold its goroutine and
	// connection for good.
	ctx, cancel := context.WithTimeout(engine.Detach(r.Context()), erasureRunLimit)
	defer cancel()
	result, err := compliance.RunSubjectErasureWithHolds(ctx, body.Identifier)
	complete := err == nil && len(result.Holds) == 0 && result.Shared == 0
	status := http.StatusOK
	var refusal string
	switch {
	case errors.Is(err, compliance.ErrSubjectLocked):
		// Asked first, because the error beside it can be the hold check's or
		// the address read's, and both of those answers say that nothing was
		// attempted.
		status = http.StatusServiceUnavailable
		refusal = "nothing was erased, but any account of the subject is now signed out and locked; repeat the request to finish the erasure"
	case errors.Is(err, compliance.ErrHoldCheckUnavailable):
		// A hold check that cannot answer is not a failed erasure, it is an
		// unanswerable one. Refusing keeps held evidence intact and tells the
		// requester to come back, which is recoverable. Erasing on a guess is
		// not.
		status = http.StatusServiceUnavailable
		refusal = "legal hold status is unavailable; erasure was not attempted"
	case errors.Is(err, compliance.ErrSubjectNotSignedOut):
		// A sign-out that failed is a database failure with nothing erased,
		// so it is refused the same way, and repeating the request is the
		// remedy.
		status = http.StatusServiceUnavailable
		refusal = "the subject could not be signed out; erasure was not attempted"
	case errors.Is(err, compliance.ErrSubjectAddressesUnresolved):
		status = http.StatusServiceUnavailable
		refusal = "the subject's addresses could not be read; erasure was not attempted"
	case err != nil, result.Shared > 0:
		status = http.StatusMultiStatus
	}
	// The caller may be gone by now, so the outcome is logged whether or not
	// anyone reads the answer. The subject is named by its reference only.
	slog.InfoContext(ctx, "subject_erasure_outcome",
		"subject_ref", compliance.SubjectRef(body.Identifier),
		"status", status,
		"complete", complete,
		"holds", len(result.Holds),
		"rows", result.Rows,
		"failed", result.Failed,
		"shared", result.Shared,
		"warnings", len(result.Warnings),
	)
	if refusal != "" {
		httpx.ErrorReq(w, r, status, refusal)
		return
	}

	resp := EraseResponse{
		Identifier: body.Identifier,
		TotalRows:  result.Rows,
		Complete:   complete,
		Holds:      result.Holds,
		Warnings:   result.Warnings,
	}
	if err != nil {
		// A partial erasure must not read as a finished one, to a caller
		// reading the body or only the status. 207 keeps it a success for a
		// client that shows the errors, and keeps it off 200. The failed
		// erasers are named by their owner, and the driver text stays in the
		// log.
		resp.Failed = result.Failed
		resp.Errors = []string{
			"not finished: " + strings.Join(result.Failed, ", "),
			"the account was not erased: it is signed out and locked until every other part has erased",
		}
		switch {
		case errors.Is(err, compliance.ErrErasureAwaitsHold):
			resp.AwaitsHold = true
		case result.AwaitingHold > 0:
			resp.Errors = append(resp.Errors, "repeat the request now to erase the part that failed")
		default:
			resp.Errors = append(resp.Errors, "repeat the request to finish the erasure")
		}
	}
	if result.AwaitingHold > 0 {
		// No address and no account is named here either.
		resp.Errors = append(resp.Errors,
			"some rows were kept because a legal hold covers another account's data; repeat the request once that hold has ended to finish the erasure")
	}
	if result.Shared > 0 {
		// The answer names no address and no account, as the log names none:
		// either would tell the caller about the other account. It offers no
		// next step, because an erasure naming the shared address erases the
		// other account.
		resp.Errors = append(resp.Errors,
			"not finished: some rows were kept because they cannot be told apart from another account's data")
	}

	// Audit log.
	h.writeAudit(r, "gdpr.erase", "gdpr_dsar", compliance.SubjectDigest(body.Identifier))

	httpx.JSON(w, status, resp)
}

// SubjectDigestsRequest is the JSON body for POST /api/admin/gdpr/subject-digests.
type SubjectDigestsRequest struct {
	Identifier string `json:"identifier" validate:"required,min=1,max=320"`
}

// SubjectDigestsResponse is the JSON response for POST
// /api/admin/gdpr/subject-digests.
type SubjectDigestsResponse struct {
	Digests []string `json:"digests"`
}

// SubjectDigests answers every value an audit entry about the identifier can
// name its subject by, the form entries are written in now first. The digest
// is keyed by an instance secret, so a caller cannot compute it and asks the
// engine instead. The forms entries were written in before stay in the list,
// because the log is hash-chained and those entries are never rewritten. Each
// lookup is audited like an export, because it tests an identifier under the
// key the digest withholds from everyone else.
// POST /api/admin/gdpr/subject-digests
// Body: {"identifier": "..."}
// Auth: super_admin.
func (h *DSARHandler) SubjectDigests(w http.ResponseWriter, r *http.Request) {
	var body SubjectDigestsRequest
	if _, err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "invalid JSON body")
		return
	}
	body.Identifier = strings.TrimSpace(body.Identifier)
	if !httpx.ValidateOrRespond(w, &body) {
		return
	}
	if middleware.ContainsNullOrControl(body.Identifier) {
		httpx.ErrorReq(w, r, http.StatusBadRequest, "identifier contains invalid characters")
		return
	}
	if !namesASubject(body.Identifier) {
		httpx.ErrorReq(w, r, http.StatusUnprocessableEntity, errNotASubject)
		return
	}
	h.writeAudit(r, "gdpr.subject_lookup", "gdpr_dsar", compliance.SubjectDigest(body.Identifier))
	httpx.JSON(w, http.StatusOK, SubjectDigestsResponse{Digests: compliance.SubjectDigests(body.Identifier)})
}

// writeAudit records the DSAR operation in the audit trail.
//
// The writer is supplied by a plugin and may be nil, and then a subject export
// completes with no audit entry behind it. That is the one operation whose
// whole point is being able to show afterwards who exported whose data, so
// the gap is reported rather than passed over: without this line the only
// trace of an unaudited export is its absence. The subject identifier is left
// out: it is the personal data the request was about.
func (h *DSARHandler) writeAudit(r *http.Request, action, resourceType, resourceID string) {
	if h.auditLog == nil {
		var actor string
		if claims := core.GetClaims(r.Context()); claims != nil {
			actor = claims.UserID
		}
		slog.WarnContext(r.Context(), "DSAR operation completed with no audit trail: no audit writer is wired",
			"action", action, "user_id", actor)
		return
	}
	ip := r.RemoteAddr
	ua := r.UserAgent()
	var userID *string
	if claims := core.GetClaims(r.Context()); claims != nil && claims.UserID != "" {
		userID = &claims.UserID
	}
	h.auditLog.LogEntry(action, resourceType, resourceID, ip, ua, userID)
}
