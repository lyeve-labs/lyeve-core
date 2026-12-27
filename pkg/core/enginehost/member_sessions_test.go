package enginehost

import (
	"errors"
	"testing"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

type someMemberSessions struct{ core.MemberSessions }

// Before the admin router wires the member sign-in, and once it is cleared,
// asking for it is an outage the caller may retry.
func TestEngineHost_MemberSessionsAnswerOnlyOnceWired(t *testing.T) {
	h := &engineHost{}
	unwired := func(when string) {
		t.Helper()
		if s, err := h.MemberSessions(); s != nil || !errors.Is(err, core.ErrServiceUnavailable) || errors.Is(err, core.ErrMemberRefused) {
			t.Fatalf("%s: sessions %v, err %v, want an outage", when, s, err)
		}
	}
	unwired("before")
	want := &someMemberSessions{}
	h.SetMemberSessions(want)
	if s, err := h.MemberSessions(); err != nil || s != want {
		t.Fatalf("wired: sessions %v, err %v, want the ones set", s, err)
	}
	h.SetMemberSessions(nil)
	unwired("cleared")
}
