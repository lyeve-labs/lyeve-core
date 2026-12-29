package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
)

func busyAnswer(t *testing.T, ctx context.Context) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/content", nil).WithContext(ctx)
	StoreError(rec, req, fmt.Errorf("list entries: %w", core.ErrDatabaseBusy), "failed")
	return rec
}

// A refused connection answers 503 with Retry-After and the busy code, and
// says the shedder shortened the wait only when it did.
func TestStoreError_DatabaseBusy(t *testing.T) {
	rec := busyAnswer(t, context.Background())
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, DatabaseRetryAfter, rec.Header().Get("Retry-After"))
	assert.Empty(t, rec.Header().Get("X-Shedding-Reason"))
	var body struct{ Code string }
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "DATABASE_BUSY", body.Code)

	ctx, scope := engine.WithAcquireScope(context.Background(), 5*time.Second)
	scope.Shed(100 * time.Millisecond)
	rec = busyAnswer(t, ctx)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "database_wait", rec.Header().Get("X-Shedding-Reason"))

	assert.True(t, errors.Is(core.ErrDatabaseBusy, core.ErrServiceUnavailable))
	assert.Equal(t, http.StatusServiceUnavailable, StatusFor(core.ErrDatabaseBusy))
}
