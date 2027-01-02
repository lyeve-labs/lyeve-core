package plugintest

import (
	"errors"
	"testing"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

type someOrganizations struct{ core.OrganizationSource }

// A plugin that adds an account to an organization has to answer for an
// engine on which nothing stores them.
func TestNewHost_OrganizationSourceIsNilWhenUnset(t *testing.T) {
	p, ok := NewHost(t, nil).(core.OrganizationSourceProvider)
	if !ok {
		t.Fatal("the test host offers no organization source")
	}
	if src := p.OrganizationSource(); src != nil {
		t.Fatalf("OrganizationSource = %v, want nil", src)
	}
	want := &someOrganizations{}
	if src := NewHost(t, nil, WithOrganizationSource(want)).(core.OrganizationSourceProvider).OrganizationSource(); src != want {
		t.Fatalf("OrganizationSource = %v, want the registered one", src)
	}
}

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
