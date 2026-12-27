package enginehost

import (
	"fmt"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// errMemberSessionsUnwired is the answer before the admin router has handed
// the host its sign-in. It is an outage the caller may retry, never a refusal.
var errMemberSessionsUnwired = fmt.Errorf("member sessions are not available yet: %w", core.ErrServiceUnavailable)

type memberSessionsBox struct{ sessions core.MemberSessions }

// SetMemberSessions wires the engine's own member sign-in, which shares its
// lockouts and refresh tokens with the staff routes. Nil clears it.
func (h *engineHost) SetMemberSessions(s core.MemberSessions) {
	h.memberSessions.Store(&memberSessionsBox{sessions: s})
}

// MemberSessions implements core.MemberSessionsProvider.
func (h *engineHost) MemberSessions() (core.MemberSessions, error) {
	if b := h.memberSessions.Load(); b != nil && b.sessions != nil {
		return b.sessions, nil
	}
	return nil, errMemberSessionsUnwired
}
