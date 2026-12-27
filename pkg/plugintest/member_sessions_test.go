package plugintest

import (
	"errors"
	"testing"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

type someMemberSessions struct{ core.MemberSessions }

// A plugin test that never registers the member sign-in sees an outage, so a
// route under test cannot pass on a session nobody issued.
func TestNewHost_MemberSessionsAnswerAnOutageWhenUnset(t *testing.T) {
	p, ok := NewHost(t, nil).(core.MemberSessionsProvider)
	if !ok {
		t.Fatal("the test host offers no member sessions")
	}
	if s, err := p.MemberSessions(); s != nil || !errors.Is(err, core.ErrServiceUnavailable) {
		t.Fatalf("MemberSessions = %v, %v: want an outage", s, err)
	}
	want := &someMemberSessions{}
	if s, err := NewHost(t, nil, WithMemberSessions(want)).(core.MemberSessionsProvider).MemberSessions(); err != nil || s != want {
		t.Fatalf("MemberSessions = %v, %v: want the registered ones", s, err)
	}
}
