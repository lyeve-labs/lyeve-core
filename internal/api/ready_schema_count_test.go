package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// Readiness reports the real schema count, because a deployment gate keys on
// it and a false zero is worse than no field.
func TestReadyHandler_SchemaCount(t *testing.T) {
	t.Run("reports what the cache holds", func(t *testing.T) {
		rec := httptest.NewRecorder()
		readyHandlerFn(&fakeDB{engine: "postgres"}, func(context.Context) (int, error) { return 42, nil })(
			rec, httptest.NewRequest(http.MethodGet, "/ready", nil))

		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if got, ok := body["schema_count"]; !ok || got.(float64) != 42 {
			t.Fatalf("schema_count = %v (present %v), want 42", got, ok)
		}
	})

	t.Run("omits the field when nothing counts", func(t *testing.T) {
		rec := httptest.NewRecorder()
		readyHandlerFn(&fakeDB{engine: "postgres"}, nil)(
			rec, httptest.NewRequest(http.MethodGet, "/ready", nil))

		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if _, ok := body["schema_count"]; ok {
			t.Fatal("a count with no counter behind it must be absent, not zero")
		}
	})
}

// tenantSchemas answers the definitions stored under the tenant of the context
// it is read with, the way the schema plugin's store reads them, and records
// whether that context carried a deadline.
type tenantSchemas struct {
	mu          sync.Mutex
	byTenant    map[string][]*core.Schema
	fail        error
	hadDeadline bool
}

func (s *tenantSchemas) GetByName(context.Context, string) (*core.Schema, error) {
	return nil, core.ErrNotFound
}

func (s *tenantSchemas) List(ctx context.Context) ([]*core.Schema, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, s.hadDeadline = ctx.Deadline()
	if s.fail != nil {
		return nil, s.fail
	}
	return s.byTenant[core.TenantIDFromCtx(ctx)], nil
}

// The count is read for the caller's tenant within the probe's deadline. Read
// with no tenant it found nothing on every install, and a gate that keys on
// schema_count read that 0 as not ready. Another tenant's definitions stay out
// of the count, and a read that fails leaves the field out instead of
// reporting 0.
func TestReadyHandler_CountsTheCallersSchemas(t *testing.T) {
	src := &tenantSchemas{byTenant: map[string][]*core.Schema{
		"default": {{Name: "articles"}},
		"globex":  {{Name: "a"}, {Name: "b"}, {Name: "c"}},
	}}
	rg := newTokenRig(t, WithSchemaSource(src))
	_, token := rg.user("admin")

	ready := func() map[string]any {
		t.Helper()
		rec := rg.do(tokenCall{method: http.MethodGet, path: "/api/admin/ready", bearer: token})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		return body
	}

	assert.Equal(t, float64(1), ready()["schema_count"])
	assert.True(t, src.hadDeadline, "the read runs within the probe's deadline")

	src.mu.Lock()
	src.fail = errors.New("schema store unreachable")
	src.mu.Unlock()
	body := ready()
	_, present := body["schema_count"]
	assert.False(t, present, "a count that could not be read is absent, not 0: %v", body)
}
