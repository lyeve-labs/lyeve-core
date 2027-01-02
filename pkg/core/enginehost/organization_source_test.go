package enginehost

import (
	"testing"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

type someOrganizations struct{ core.OrganizationSource }

// organizationSources stands in for the activator: what it answers changes as
// the plugin holding the role starts and stops.
type organizationSources struct{ current core.OrganizationSource }

func (s *organizationSources) OrganizationSource() core.OrganizationSource { return s.current }

func TestEngineHost_OrganizationSource_AsksTheSourceOnEveryCall(t *testing.T) {
	h := &engineHost{}
	var host core.OrganizationSourceProvider = h
	if got := host.OrganizationSource(); got != nil {
		t.Fatalf("OrganizationSource() before wiring = %v, want nil", got)
	}
	src := &organizationSources{}
	h.WithOrganizationSources(src)
	if got := host.OrganizationSource(); got != nil {
		t.Fatalf("OrganizationSource() with no holder = %v, want nil", got)
	}
	src.current = &someOrganizations{}
	if got := host.OrganizationSource(); got != src.current {
		t.Fatalf("OrganizationSource() = %v, want the holder's", got)
	}
	src.current = nil
	if got := host.OrganizationSource(); got != nil {
		t.Errorf("OrganizationSource() after the holder stopped = %v, want nil", got)
	}
}
