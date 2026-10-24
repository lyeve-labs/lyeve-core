package testdb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/mysql"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/lyeve-labs/lyeve-core/internal/testdialect"
)

// The shared MySQL container waits as long as the harness says it may. A
// combined wait carries a deadline of its own, which bounds every condition
// inside it, so a condition's longer timeout counts only when the combined
// deadline is as long. The request is read as the module builds it, and the
// run stops before any container starts.
func TestMySQLContainer_WaitsTheWholeStartupBound(t *testing.T) {
	testdialect.Require(t, "mysql")
	stop := errors.New("request read")
	var waiting wait.Strategy
	opts := append(mysqlContainerOptions(), testcontainers.CustomizeRequestOption(func(req *testcontainers.GenericContainerRequest) error {
		waiting = req.WaitingFor
		return stop
	}))
	_, err := mysql.Run(context.Background(), "mysql:8", opts...)
	require.ErrorIs(t, err, stop)
	require.NotNil(t, waiting)

	all, ok := waiting.(*wait.MultiStrategy)
	require.True(t, ok, "%T", waiting)
	for _, inner := range all.Strategies {
		timed, ok := inner.(wait.StrategyTimeout)
		require.True(t, ok, "%T sets no timeout", inner)
		require.NotNil(t, timed.Timeout(), "%T falls back to a one-minute default", inner)
		require.GreaterOrEqual(t, *timed.Timeout(), mysqlStartupWait, "%T", inner)
	}

	var probe deadlineProbe
	all.Strategies = []wait.Strategy{&probe}
	require.NoError(t, all.WaitUntilReady(context.Background(), nil))
	require.True(t, probe.bounded, "the combined wait has no deadline")
	require.Greater(t, probe.left, mysqlStartupWait-time.Second, "the combined wait")
}
