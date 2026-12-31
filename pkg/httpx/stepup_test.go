package httpx_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/httpx"
)

// stepUpHost answers a code check with code and a password check with
// password, and counts the answers it was given.
type stepUpHost struct {
	core.Host
	code, password func(answer string) error
	passwords      int
}

func (h *stepUpHost) CheckStepUp(_ *http.Request, factor, answer string) error {
	if factor == core.StepUpCode {
		return h.code(answer)
	}
	h.passwords++
	return h.password(answer)
}

func always(err error) func(string) error { return func(string) error { return err } }

// expects asks for an answer when it is empty and refuses any but want.
func expects(want string) func(string) error {
	return func(answer string) error {
		switch answer {
		case "":
			return core.ErrStepUpRequired
		case want:
			return nil
		}
		return core.ErrStepUpRefused
	}
}

func lockedOnAnswer(answer string) error {
	if answer == "" {
		return core.ErrStepUpRequired
	}
	return core.ErrStepUpLocked
}

func TestConfirmStepUp(t *testing.T) {
	noApp := always(core.ErrStepUpUnavailable)
	tests := []struct {
		name               string
		host               core.Host
		mfaCode, password  string
		wantStatus         int
		wantBody           string
		wantPasswordChecks int
	}{
		{"right password", &stepUpHost{code: noApp, password: expects("right")}, "", "right", http.StatusOK, "", 1},
		{"no password", &stepUpHost{code: noApp, password: expects("right")}, "", "", http.StatusForbidden, "password is required to confirm this change.", 1},
		{"wrong password", &stepUpHost{code: noApp, password: expects("right")}, "", "wrong", http.StatusForbidden, "The password is not valid.", 1},
		{"password locked", &stepUpHost{code: noApp, password: lockedOnAnswer}, "", "right", http.StatusTooManyRequests, "Too many failed password attempts. Try again later.", 1},
		{"right code", &stepUpHost{code: expects("123456"), password: expects("right")}, " 123456 ", "", http.StatusOK, "", 0},
		{"password beside an authenticator app", &stepUpHost{code: expects("123456"), password: expects("right")}, "", "right", http.StatusForbidden, "mfa_code is required: this account has MFA enrolled.", 0},
		{"wrong code", &stepUpHost{code: expects("123456"), password: expects("right")}, "000000", "right", http.StatusForbidden, "The MFA code is not valid.", 0},
		{"code already used", &stepUpHost{code: func(answer string) error {
			if answer == "" {
				return core.ErrStepUpRequired
			}
			return core.ErrStepUpReplayed
		}, password: expects("right")}, "123456", "right", http.StatusForbidden, "This MFA code was already used. Wait for the next one.", 0},
		{"code locked", &stepUpHost{code: lockedOnAnswer, password: expects("right")}, "123456", "", http.StatusTooManyRequests, "Too many MFA attempts. Try again later.", 0},
		{"passkey only", &stepUpHost{code: always(core.ErrStepUpPasskeyOnly), password: expects("right")}, "", "right", http.StatusForbidden, "This account's only second factor is a passkey, which cannot confirm this change.", 0},
		{"no factor at all", &stepUpHost{code: noApp, password: noApp}, "", "right", http.StatusForbidden, "This change needs a signed-in session whose account has a password or an authenticator app.", 1},
		{"capability denied", &stepUpHost{code: always(core.ErrCapDenied), password: expects("right")}, "", "right", http.StatusServiceUnavailable, "account check unavailable", 0},
		{"probe accepted with no answer", &stepUpHost{code: always(nil), password: expects("right")}, "", "right", http.StatusServiceUnavailable, "account check unavailable", 0},
		{"password check failed", &stepUpHost{code: noApp, password: always(core.ErrServiceUnavailable)}, "", "right", http.StatusServiceUnavailable, "account check unavailable", 1},
		{"host without the checks", nil, "", "right", http.StatusServiceUnavailable, "account check unavailable", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			ok := httpx.ConfirmStepUp(rec, httptest.NewRequest(http.MethodPost, "/", nil), tt.host, tt.mfaCode, tt.password)

			assert.Equal(t, tt.wantStatus == http.StatusOK, ok)
			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Contains(t, rec.Body.String(), tt.wantBody)
			if h, isHost := tt.host.(*stepUpHost); isHost {
				assert.Equal(t, tt.wantPasswordChecks, h.passwords, "password checks")
			}
		})
	}
}
