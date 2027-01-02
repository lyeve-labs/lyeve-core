package main

import (
	"context"
	"slices"
	"testing"

	"github.com/lyeve-labs/lyeve-core/internal/api"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
	"github.com/lyeve-labs/lyeve-core/pkg/plugintest/mockhost"
)

// engineMemberRoutes and pluginMemberRoutes are every route of this build
// that may take the token of a person signed in to a built site. A new line
// opens a route to people outside the organization, so it goes here only once
// its handler is known to hold each of them to what is theirs.
var (
	engineMemberRoutes = []string{
		"GET /api/v1/content/{schema}",
		"GET /api/v1/content/{schema}/cursor",
		"GET /api/v1/content/{schema}/{id}",
		"GET /api/v1/content/{schema}/{id}/relations/{field}",
		"POST /api/v1/content/{schema}",
		"PUT /api/v1/content/{schema}/{id}",
		"DELETE /api/v1/content/{schema}/{id}",
	}
	pluginMemberRoutes = []string{
		"POST /api/v1/gdpr/erase",
		"POST /api/v1/gdpr/erase/step-up/email",
		"GET /api/v1/builder/sites/{site}/members/me",
		"POST /api/v1/builder/sites/{site}/members/me/password",
		"GET /api/v1/mfa/member/status",
		"POST /api/v1/mfa/member/totp/setup",
		"POST /api/v1/mfa/member/totp/verify",
		"POST /api/v1/mfa/member/totp/disable",
		"POST /api/v1/mfa/member/backup-codes/regenerate",
	}
)

func TestMemberRoutes_MatchTheFixedList(t *testing.T) {
	if !slices.Equal(api.EngineMemberRoutes, engineMemberRoutes) {
		t.Errorf("the engine opens %v to site members, want %v", api.EngineMemberRoutes, engineMemberRoutes)
	}
	for _, name := range core.RegisteredPlugins() {
		p := plugin.LookupPlugin(name)()
		routed, ok := p.(core.RoutesPlugin)
		if !ok {
			continue
		}
		// Some plugins declare no route until they start. A few refuse a host
		// with no database, and those declare theirs without it.
		if err := p.Start(context.Background(), mockhost.New(t).Host()); err != nil {
			t.Logf("%s did not start: %v", name, err)
		}
		t.Cleanup(func() { _ = p.Stop(context.Background()) })
		routes := routed.Routes()
		if len(routes) == 0 {
			t.Errorf("%s declares no route here, so this test cannot judge it", name)
		}
		for _, rd := range routes {
			if route := rd.Method + " " + rd.Pattern; rd.Members && !slices.Contains(pluginMemberRoutes, route) {
				t.Errorf("%s opens %s to site members, and it is not on the list", name, route)
			}
		}
	}
}
