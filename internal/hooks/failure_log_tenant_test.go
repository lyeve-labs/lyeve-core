package hooks_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugintest"
)

// The admins of a tenant read every line filed under it. A subscriber's error
// can hold driver text, and a broker's error its address, so each of these
// lines is filed under no tenant and names the tenant in a field of its own.
func TestFailureLines_AreFiledUnderNoTenant(t *testing.T) {
	const cause = "dial tcp 10.0.0.7:5432: connection refused"
	failing := errors.New(cause)
	for name, tc := range map[string]struct {
		line string
		want string
		run  func(ctx context.Context)
	}{
		"subscriber": {
			line: "hooks: subscriber failed on an event that already happened",
			want: cause,
			run: func(ctx context.Context) {
				r := hooks.NewRegistry()
				r.Register("articles", hooks.AfterUpdate, func(context.Context, hooks.Event) error { return failing })
				require.ErrorIs(t, r.Run(ctx, hooks.Event{Type: hooks.AfterUpdate, Schema: "articles"}), failing)
			},
		},
		"system subscriber": {
			line: "hooks: subscriber failed on an event that already happened",
			want: cause,
			run: func(ctx context.Context) {
				r := hooks.NewRegistry()
				r.RegisterSystem("user.deleted", func(context.Context, map[string]any) error { return failing })
				require.ErrorIs(t, r.RunSystem(ctx, "user.deleted", nil), failing)
			},
		},
		"bus publish": {
			line: "bus hook: publish failed",
			want: cause,
			run: func(ctx context.Context) {
				publish := hooks.NewBusHook(&fakePublisher{err: failing})
				require.NoError(t, publish(ctx, hooks.Event{Type: hooks.AfterCreate, Schema: "articles"}))
			},
		},
		"bus marshal": {
			line: "bus hook: marshal failed",
			want: "unsupported type",
			run: func(ctx context.Context) {
				publish := hooks.NewBusHook(&fakePublisher{})
				require.NoError(t, publish(ctx, hooks.Event{
					Type: hooks.AfterCreate, Schema: "articles", Data: map[string]any{"v": make(chan int)},
				}))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			stored := plugintest.CaptureEngineLog(t, nil)
			tc.run(core.WithTenantID(context.Background(), "acme"))

			lines := stored.Mentioning(tc.line)
			require.Len(t, lines, 1)
			assert.Contains(t, plugintest.LineText(lines[0]), tc.want)
			assert.Equal(t, "acme", lines[0].Attrs["tenant"])
			assert.NotContains(t, lines[0].Attrs, "tenant_id", "the tenant's admins read the cause")
		})
	}
}
