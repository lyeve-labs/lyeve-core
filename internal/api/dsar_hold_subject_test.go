package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"

	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugintest"
)

// namedHolds holds the subjects it is keyed by, compared in lower case as a
// hold's filter is.
type namedHolds map[string]string

func (h namedHolds) SubjectHolds(_ context.Context, identifier string) ([]compliance.HoldRef, error) {
	id, ok := h[strings.ToLower(identifier)]
	if !ok {
		return nil, nil
	}
	return []compliance.HoldRef{{ID: id, Reason: "litigation"}}, nil
}

// A hold names a person by account id or by address, and an erasure request
// may use the other one. The hold check compared the identifier as typed, so
// an erasure by address removed what a hold on the account keeps, and an
// erasure by account id what a hold on the address keeps.
func TestDSARHandler_Erase_HoldUnderAnotherNameOfTheSubject(t *testing.T) {
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		ctx := context.Background()
		q := host.Querier(ctx)
		tag := uuid.NewString()[:8]
		email, provider, linked := "josé-"+tag+"@example.com", "idp-"+tag+"@example.com", "linked-"+tag+"@example.com"
		notAnAddress := uuid.NewString()

		// The two accounts that hold the provider address are in different
		// tenants, and an erasure by that address reaches both.
		account, elsewhere, unrelated := uuid.New(), uuid.New(), uuid.New()
		for _, a := range []struct {
			id                      uuid.UUID
			email, provider, tenant string
		}{
			{account, email, provider, "acme"},
			{elsewhere, "local-" + tag + "@brand.invalid", provider, "brand"},
			{unrelated, "other-" + tag + "@example.com", notAnAddress, "acme"},
		} {
			_, err := q.Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, provider_email, tenant_id) VALUES ($1, $2, '', $3, $4)`,
				a.id, a.email, a.provider, a.tenant)
			require.NoError(t, err)
		}

		links := "links_" + tag
		_, err := q.Exec(ctx, `CREATE TABLE `+links+` (address VARCHAR(255) NOT NULL)`)
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = q.Exec(context.Background(), `DROP TABLE `+links) })
		linkErasure := compliance.SubjectErasure{
			Tables: []string{links},
			Erase:  func(context.Context, core.Host, string) (int64, error) { return 0, nil },
			Addresses: func(_ context.Context, _ core.Host, accountID string) ([]string, error) {
				if accountID != account.String() {
					return nil, nil
				}
				return []string{linked}, nil
			},
			Holders: func(_ context.Context, _ core.Host, tenant, address string) ([]compliance.SubjectAccount, error) {
				if tenant != "" && tenant != "acme" || !strings.Contains(address, "linked-") {
					return nil, nil
				}
				return []compliance.SubjectAccount{{ID: account.String(), Tenant: "acme", Addresses: []string{linked}}}, nil
			},
		}

		for _, tc := range []struct {
			name, held, identifier string
			wantHeld               bool
		}{
			{"account held, erased by address", account.String(), email, true},
			{"account held, erased by address in another case", account.String(), strings.ToUpper(email), true},
			{"account held, erased by provider address", account.String(), provider, true},
			{"account of another tenant held, erased by the address both hold", elsewhere.String(), provider, true},
			{"account held, erased by linked address", account.String(), linked, true},
			{"address held, erased by account id", email, account.String(), true},
			{"address held decomposed, erased by account id", norm.NFD.String(email), account.String(), true},
			{"provider address held, erased by account id", provider, account.String(), true},
			{"provider address held, erased by address", provider, email, true},
			{"linked address held, erased by account id", linked, account.String(), true},
			{"address held, erased by linked address", email, linked, true},
			{"identifier held, no account", "form-" + tag + "@example.com", "form-" + tag + "@example.com", true},
			{"another account held", unrelated.String(), email, false},
			{"provider value that is no address held", notAnAddress, unrelated.String(), false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				compliance.ResetHoldChecker()
				t.Cleanup(compliance.ResetHoldChecker)
				compliance.ResetSubjectErasers()
				t.Cleanup(compliance.ResetSubjectErasers)
				compliance.RegisterHoldChecker(namedHolds{strings.ToLower(tc.held): "h-1"})
				eraser := &recordingEraser{}
				compliance.RegisterSubjectEraser(plugintest.SubjectAccounts(host))
				compliance.RegisterSubjectEraser(compliance.NewDeclaredEraser("links", host, linkErasure))
				compliance.RegisterSubjectEraser(eraser)

				body, err := json.Marshal(EraseRequest{Identifier: tc.identifier})
				require.NoError(t, err)
				req := httptest.NewRequest(http.MethodPost, "/api/admin/gdpr/erase", strings.NewReader(string(body)))
				req.Header.Set("Content-Type", "application/json")
				rr := httptest.NewRecorder()
				NewDSARHandler(&mockAuditWriter{}, nil, nil, nil).Erase(rr, req)

				var resp EraseResponse
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp), rr.Body.String())
				if !tc.wantHeld {
					assert.Empty(t, resp.Holds)
					assert.Len(t, eraser.seen, 1)
					return
				}
				assert.Equal(t, []compliance.HoldRef{{ID: "h-1", Reason: "litigation"}}, resp.Holds, "the hold is reported once")
				assert.False(t, resp.Complete)
				assert.Empty(t, eraser.seen, "the erasure ran over an active hold")
			})
		}
	})
}
