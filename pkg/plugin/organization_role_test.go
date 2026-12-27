package plugin

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// organizationKeeper is a plugin of any name that puts every account in one
// organization.
type organizationKeeper struct {
	*fakePlugin
	org uuid.UUID
}

func (p *organizationKeeper) OrganizationSource() core.OrganizationSource { return p }

func (p *organizationKeeper) OrganizationOf(context.Context, string, uuid.UUID) (uuid.UUID, error) {
	return p.org, nil
}

func (p *organizationKeeper) Join(context.Context, string, uuid.UUID, uuid.UUID, uuid.UUID) error {
	return nil
}

func TestOrganizationSource_ComesFromTheRunningPluginThatImplementsIt(t *testing.T) {
	assert.Nil(t, startRolePlugins(t, newFakePlugin("bystander")).OrganizationSource())

	keeper := &organizationKeeper{fakePlugin: newFakePlugin("any-name"), org: uuid.New()}
	a := startRolePlugins(t, newFakePlugin("bystander"), keeper)
	src := a.OrganizationSource()
	require.NotNil(t, src)
	org, err := src.OrganizationOf(context.Background(), "acme", uuid.New())
	require.NoError(t, err)
	assert.Equal(t, keeper.org, org)

	require.NoError(t, a.Stop(context.Background()))
	assert.Nil(t, a.OrganizationSource(), "the role outlived the plugin that held it")
}

func TestOrganizationSource_TwoImplementersRefuseTheBoot(t *testing.T) {
	a := startRolePlugins(t,
		&organizationKeeper{fakePlugin: newFakePlugin("keeper-b")},
		&organizationKeeper{fakePlugin: newFakePlugin("keeper-a")},
	)

	err := a.CheckRoles()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "core.OrganizationSourceProvider")
	assert.Nil(t, a.OrganizationSource(), "a role two plugins claim is wired from neither")
}
