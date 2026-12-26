package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMemberOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		roles []string
		want  bool
	}{
		"no list":                    {nil, false},
		"empty":                      {[]string{}, false},
		"member alone":               {[]string{RoleSiteMember}, true},
		"member twice":               {[]string{RoleSiteMember, RoleSiteMember}, true},
		"member with editor":         {[]string{RoleSiteMember, "editor"}, false},
		"editor before member":       {[]string{"editor", RoleSiteMember}, false},
		"editor":                     {[]string{"editor"}, false},
		"a custom role named member": {[]string{"member"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, MemberOnly(tc.roles))
		})
	}
}
