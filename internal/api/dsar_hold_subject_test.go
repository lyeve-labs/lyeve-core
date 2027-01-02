package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
		refused, left, leftToo := "refused-"+tag+".@example.com", "left-"+tag+"@example.com", "too-"+tag+"@example.com"
		require.False(t, core.ValidEmail(refused))
		notAnAddress := uuid.NewString()
		// A record that links an account, one that only holds the linked
		// address, and one an erased account left.
		record, loose, leftRecord := uuid.NewString(), uuid.NewString(), uuid.NewString()

		// The two accounts that hold the provider address are in different
		// tenants, and an erasure by that address reaches both.
		account, elsewhere, unrelated, erased := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		for _, a := range []struct {
			id                      uuid.UUID
			email, provider, tenant string
		}{
			{account, email, provider, "acme"},
			{elsewhere, "local-" + tag + "@brand.invalid", provider, "brand"},
			{unrelated, "other-" + tag + "@example.com", notAnAddress, "acme"},
			{erased, "erased-" + tag + "@localhost", "", "brand"},
		} {
			_, err := q.Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, provider_email, tenant_id) VALUES ($1, $2, '', $3, $4)`,
				a.id, a.email, a.provider, a.tenant)
			require.NoError(t, err)
		}

		_, err := q.Exec(ctx, `UPDATE sys_users SET anonymized = $1 WHERE id = $2`, true, erased)
		require.NoError(t, err)

		links := "links_" + tag
		_, err = q.Exec(ctx, `CREATE TABLE `+links+` (address VARCHAR(255) NOT NULL)`)
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = q.Exec(context.Background(), `DROP TABLE `+links) })
		linkErasure := compliance.SubjectErasure{
			Tables: []string{links},
			Erase:  func(context.Context, core.Host, string) (int64, error) { return 0, nil },
			Addresses: func(_ context.Context, _ core.Host, accountID string) ([]string, error) {
				switch accountID {
				case account.String():
					return []string{linked, refused}, nil
				case erased.String():
					return []string{left, leftToo}, nil
				}
				return nil, nil
			},
			Holders: func(_ context.Context, _ core.Host, tenant, address string) ([]compliance.SubjectAccount, error) {
				switch {
				case strings.HasPrefix(address, "linked-") && (tenant == "" || tenant == "acme"):
					return []compliance.SubjectAccount{{ID: account.String(), Tenant: "acme", Addresses: []string{linked}}}, nil
				case strings.HasPrefix(address, "left-") && tenant == "":
					return []compliance.SubjectAccount{{ID: erased.String(), Tenant: "brand", Addresses: []string{left}}}, nil
				}
				return nil, nil
			},
			Names: func(ctx context.Context, _ core.Host, identifier string) ([]string, error) {
				var names []string
				switch identifier {
				case account.String():
					names = append(names, record)
				case erased.String():
					names = append(names, leftRecord)
				}
				for _, a := range compliance.SubjectAddresses(ctx, identifier) {
					if compliance.SameAddress(a.Address, linked) {
						names = append(names, loose)
					}
				}
				return names, nil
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
			{"linked address the engine refuses held, erased by account id", refused, account.String(), true},
			{"erased account held, erased by the address of a link it left", erased.String(), left, true},
			{"address of a link an erased account left held, erased by account id", left, erased.String(), true},
			{"address of one link an erased account left held, erased by another's", leftToo, left, true},
			{"record of the account held, erased by account id", record, account.String(), true},
			{"record of the account held, erased by address", record, email, true},
			{"record of the account held, erased by linked address", record, linked, true},
			{"record with the linked address held, erased by account id", loose, account.String(), true},
			{"record with the linked address held, erased by that address", loose, linked, true},
			{"record an erased account left held, erased by its address", leftRecord, left, true},
			{"record of another account held", record, unrelated.String(), false},
			{"another account held, erased by an erased account's id", account.String(), erased.String(), false},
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

// The accounts and addresses a plugin links to each other decide which holds
// apply, so an erasure that cannot read them is refused as one whose hold
// check failed.
func TestDSARHandler_Erase_UnreadableLinksRefuse(t *testing.T) {
	down := errors.New("connection refused: 127.0.0.1:5432")
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		for _, tc := range []struct {
			name, identifier string
			links            compliance.SubjectErasure
		}{
			{"holders of an address", "linked@example.com", compliance.SubjectErasure{
				Holders: func(context.Context, core.Host, string, string) ([]compliance.SubjectAccount, error) {
					return nil, down
				},
			}},
			{"addresses an erased account left", uuid.NewString(), compliance.SubjectErasure{
				Addresses: func(context.Context, core.Host, string) ([]string, error) { return nil, down },
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				compliance.ResetHoldChecker()
				t.Cleanup(compliance.ResetHoldChecker)
				compliance.ResetSubjectErasers()
				t.Cleanup(compliance.ResetSubjectErasers)
				compliance.RegisterHoldChecker(namedHolds{})
				eraser := &recordingEraser{}
				compliance.RegisterSubjectEraser(plugintest.SubjectAccounts(host))
				compliance.RegisterSubjectEraser(eraser)
				tc.links.Tables = []string{"sys_users"}
				tc.links.Erase = func(context.Context, core.Host, string) (int64, error) { return 0, nil }
				compliance.RegisterSubjectEraser(compliance.NewDeclaredEraser("links", host, tc.links))

				req := httptest.NewRequest(http.MethodPost, "/api/admin/gdpr/erase", strings.NewReader(`{"identifier":"`+tc.identifier+`"}`))
				req.Header.Set("Content-Type", "application/json")
				rr := httptest.NewRecorder()
				NewDSARHandler(&mockAuditWriter{}, nil, nil, nil).Erase(rr, req)

				assert.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body.String())
				assert.Contains(t, rr.Body.String(), "legal hold status is unavailable")
				assert.NotContains(t, rr.Body.String(), "127.0.0.1")
				assert.Empty(t, eraser.seen)
			})
		}
	})
}

// visitedAccount resolves the subject to one account in acme whose second
// address a held account of another tenant holds too. Its erasure runs last,
// as the engine's account eraser does.
type visitedAccount struct {
	sharingAccount
	// neighbor adds an address another account of the same tenant holds.
	neighbor bool
}

const visitorID = "0b9d7e4c-1a2f-4e6b-8c3d-5f7a9e1b2c40"

func (visitedAccount) ErasesAccount() {}

func (a visitedAccount) SubjectAccounts(ctx context.Context, identifier string) ([]compliance.SubjectAccount, error) {
	if identifier == "both@example.com" {
		return []compliance.SubjectAccount{{ID: visitorID, Tenant: "globex", Addresses: []string{identifier}}}, nil
	}
	accounts, err := a.sharingAccount.SubjectAccounts(ctx, identifier)
	if a.neighbor {
		accounts[0].Addresses = append(accounts[0].Addresses, "desk@example.com")
	}
	return accounts, err
}

func (a visitedAccount) AddressHolders(_ context.Context, tenant, address string) ([]compliance.SubjectAccount, error) {
	if !a.neighbor || address != "desk@example.com" {
		return nil, nil
	}
	return []compliance.SubjectAccount{{ID: "4c8e1f7a-3d5b-4a9c-b2e6-7f0d1a3c5e84", Tenant: tenant, Addresses: []string{address}}}, nil
}

type failingEraser struct{ err error }

func (failingEraser) EraserName() string { return "mail" }

func (f failingEraser) EraseSubject(context.Context, string) (int64, error) { return 0, f.err }

// An erasure that keeps rows because of a hold on somebody else tells the
// caller to come back when the hold has ended, not at once, and names neither
// the address nor the other account.
func TestDSARHandler_Erase_WaitsForAHoldOnAnotherAccount(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		neighbor bool
		failed   []string
		reasons  int
		now      bool
	}{
		{"nothing failed", nil, false, []string{"account"}, 3, false},
		{"a part failed too", errors.New("connection refused: 127.0.0.1:5432"), false, []string{"mail", "account"}, 4, true},
		{"an address is shared too", nil, true, []string{"account"}, 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() {
				compliance.ResetSubjectErasers()
				compliance.ResetHoldChecker()
			})
			compliance.RegisterSubjectEraser(visitedAccount{neighbor: tc.neighbor})
			compliance.RegisterSubjectEraser(failingEraser{tc.err})
			compliance.RegisterHoldChecker(namedHolds{visitorID: "h-1"})

			req := httptest.NewRequest(http.MethodPost, "/api/admin/gdpr/erase", bytes.NewBufferString(`{"identifier": "own@example.com"}`))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			NewDSARHandler(nil, nil, nil, nil).Erase(rr, req)

			require.Equal(t, http.StatusMultiStatus, rr.Code, rr.Body.String())
			var resp EraseResponse
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
			assert.False(t, resp.Complete)
			assert.Equal(t, tc.failed, resp.Failed)
			assert.Equal(t, !tc.now, strings.Contains(rr.Body.String(), `"awaits_hold":true`),
				"the field is set only while there is nothing to fix: %s", rr.Body.String())
			assert.Empty(t, resp.Holds, "no hold is on the subject")
			reasons := strings.Join(resp.Errors, "\n")
			assert.Len(t, resp.Errors, tc.reasons)
			assert.Contains(t, reasons, "a legal hold covers another account's data; repeat the request once that hold has ended to finish the erasure")
			assert.Contains(t, reasons, "signed out and locked")
			assert.Equal(t, tc.neighbor, strings.Contains(reasons, "cannot be told apart from another account's data"),
				"no repeat reaches the shared rows, so the answer names them while it waits: %s", reasons)
			assert.NotContains(t, reasons, "repeat the request to finish", "a repeat before the hold ends cannot finish")
			assert.Equal(t, tc.now, strings.Contains(reasons, "repeat the request now to erase the part that failed"), reasons)
			for _, private := range []string{"@", visitorID, "globex", "h-1", "127.0.0.1"} {
				assert.NotContains(t, reasons, private)
			}
		})
	}
}
