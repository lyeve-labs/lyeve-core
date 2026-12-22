package api

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// confirmedCaller is a caller who gave the right step-up answer, for the tests
// of what a guarded change does once it is confirmed.
type confirmedCaller struct{}

func (confirmedCaller) confirmCaller(*http.Request, string, string) (int, string) { return 0, "" }

// A new super admin and a password set on an account each hand whoever holds
// the session a credential that outlives it, so both ask the caller for the
// same confirmation issuing an admin token asks for, and count a wrong answer
// the same way.
func TestUsersHandler_SuperAdminWritesNeedStepUp(t *testing.T) {
	rg := newTokenRig(t)
	_, session := rg.user("super_admin")
	target, _ := rg.user("editor")

	cases := []struct {
		name   string
		call   func(answer map[string]any) tokenCall
		passed int
	}{
		{
			name: "create a super admin",
			call: func(answer map[string]any) tokenCall {
				body := map[string]any{"email": "root-" + uuid.NewString()[:8] + "@example.com", "password": "A-long-enough-one-1", "roles": []string{"super_admin"}}
				for k, v := range answer {
					body[k] = v
				}
				return tokenCall{method: http.MethodPost, path: "/api/admin/users", bearer: session, body: body}
			},
			passed: http.StatusCreated,
		},
		{
			name: "grant super admin",
			call: func(answer map[string]any) tokenCall {
				body := map[string]any{"roles": []string{"super_admin"}}
				for k, v := range answer {
					body[k] = v
				}
				return tokenCall{method: http.MethodPut, path: "/api/admin/users/" + target.ID.String() + "/roles", bearer: session, body: body}
			},
			passed: http.StatusOK,
		},
		{
			name: "set a password",
			call: func(answer map[string]any) tokenCall {
				body := map[string]any{"password": "The-new-password-2", "remove_passkeys": false}
				for k, v := range answer {
					body[k] = v
				}
				return tokenCall{method: http.MethodPut, path: "/api/admin/users/" + target.ID.String() + "/password", bearer: session, body: body}
			},
			passed: http.StatusOK,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := rg.do(tc.call(nil))
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "password is required to confirm this change.")

			rec = rg.do(tc.call(map[string]any{"current_password": "not-the-password"}))
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "The password is not valid.")

			rec = rg.do(tc.call(map[string]any{"current_password": tokenTestPassword}))
			require.Equal(t, tc.passed, rec.Code, rec.Body.String())
		})
	}
}

// Roles below super admin, and an account that already holds it, change
// without the confirmation, so the guard asks only where a new super admin
// would appear.
func TestUsersHandler_LesserRoleWritesSkipStepUp(t *testing.T) {
	rg := newTokenRig(t)
	_, session := rg.user("super_admin")
	target, _ := rg.user("editor")
	root, _ := rg.user("super_admin")

	rec := rg.do(tokenCall{method: http.MethodPost, path: "/api/admin/users", bearer: session,
		body: map[string]any{"email": "ed-" + uuid.NewString()[:8] + "@example.com", "password": "A-long-enough-one-1", "roles": []string{"editor"}}})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	rec = rg.do(tokenCall{method: http.MethodPut, path: "/api/admin/users/" + target.ID.String() + "/roles", bearer: session,
		body: map[string]any{"roles": []string{"admin"}}})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = rg.do(tokenCall{method: http.MethodPut, path: "/api/admin/users/" + root.ID.String() + "/roles", bearer: session,
		body: map[string]any{"roles": []string{"super_admin", "editor"}}})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
