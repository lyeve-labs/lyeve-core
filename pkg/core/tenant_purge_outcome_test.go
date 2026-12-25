package core_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
)

func TestTenantPurgeOutcome_RunsEachRegisteredOutcomeOnceInOrder(t *testing.T) {
	ctx, end := core.WithTenantPurgeOutcomes(context.Background())
	var got []string
	assert.True(t, core.OnTenantPurgeOutcome(ctx, func(_ context.Context, committed bool) {
		got = append(got, "first", map[bool]string{true: "commit", false: "rollback"}[committed])
	}))
	assert.True(t, core.OnTenantPurgeOutcome(ctx, func(_ context.Context, committed bool) {
		got = append(got, "second", map[bool]string{true: "commit", false: "rollback"}[committed])
	}))

	end(ctx, false)
	end(ctx, true)

	assert.Equal(t, []string{"first", "rollback", "second", "rollback"}, got)
}

func TestTenantPurgeOutcome_RefusedOutsideADeleteAndAfterItEnds(t *testing.T) {
	ran := false
	fn := func(context.Context, bool) { ran = true }

	assert.False(t, core.OnTenantPurgeOutcome(context.Background(), fn))

	ctx, end := core.WithTenantPurgeOutcomes(context.Background())
	end(ctx, true)
	assert.False(t, core.OnTenantPurgeOutcome(ctx, fn))
	end(ctx, true)
	assert.False(t, ran)
}

// A tenant delete runs past a request's write bound under load. The bound
// must not cut it, or every retry would roll it back again.
func TestWithTenantPurgeOutcomes_ReleasesTheWriteBound(t *testing.T) {
	var cleared []time.Time
	ctx, b := engine.WithWriteBound(context.Background(), 20*time.Millisecond, time.Second, func(d time.Time) error {
		cleared = append(cleared, d)
		return nil
	})
	defer b.End()
	_, end := core.WithTenantPurgeOutcomes(ctx)
	defer end(ctx, false)
	time.Sleep(60 * time.Millisecond)
	assert.NoError(t, ctx.Err(), "the write bound cut a tenant delete")
	assert.Equal(t, []time.Time{{}}, cleared, "the delete's answer keeps no write deadline")
}
