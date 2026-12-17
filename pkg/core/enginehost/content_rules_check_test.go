package enginehost

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/contentrules"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// checkCountingEngine is a schema engine whose rules count every write they
// refuse, and judge a check without counting it.
type checkCountingEngine struct {
	core.SchemaEngine
	writes, checks int
}

func (e *checkCountingEngine) PrepareCreate(_ context.Context, _ *core.Schema, data map[string]any) (map[string]any, []core.SchemaValidationError, error) {
	e.writes++
	return data, nil, nil
}

func (e *checkCountingEngine) ValidatePatch(context.Context, *core.Schema, map[string]any, map[string]any) ([]core.SchemaValidationError, error) {
	e.writes++
	return nil, nil
}

func (e *checkCountingEngine) CheckCreate(_ context.Context, _ *core.Schema, data map[string]any) (map[string]any, []core.SchemaValidationError, error) {
	e.checks++
	return data, nil, nil
}

func (e *checkCountingEngine) CheckPatch(context.Context, *core.Schema, map[string]any, map[string]any) ([]core.SchemaValidationError, error) {
	e.checks++
	return nil, nil
}

// A plugin that only checks a body reads the rules through its scoped host
// over this host. The check has to reach the engine another plugin
// registered, or every check falls back to the methods that count.
func TestEngineHost_CheckReachesTheRegisteredEngine(t *testing.T) {
	h := &engineHost{}
	engine := &checkCountingEngine{}
	require.NoError(t, core.NewScopedHost(h, "owner", core.CapSchema).RegisterSchemaEngine(engine))

	reader := core.NewScopedHost(h, "reader", 0)
	_, _, err := contentrules.CheckCreate(context.Background(), reader, &core.Schema{}, map[string]any{})
	require.NoError(t, err)
	_, err = contentrules.CheckPatch(context.Background(), reader, &core.Schema{}, map[string]any{}, nil)
	require.NoError(t, err)

	assert.Equal(t, 2, engine.checks)
	assert.Equal(t, 0, engine.writes)
}
