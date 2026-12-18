package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// storingEngine is a schema engine that keeps each applied definition as it
// was given and answers it back.
type storingEngine struct {
	core.SchemaEngine
	mu   sync.Mutex
	defs map[string]json.RawMessage
}

func (e *storingEngine) Apply(_ context.Context, name string, def json.RawMessage) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.defs[name] = def
	return nil
}

func (e *storingEngine) PreviewDDL(context.Context, string, json.RawMessage) ([]core.DDLStatement, error) {
	return nil, nil
}

func (e *storingEngine) Get(_ context.Context, name string) (json.RawMessage, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	def, ok := e.defs[name]
	if !ok {
		return nil, core.ErrNotFound
	}
	return def, nil
}

func (e *storingEngine) List(context.Context) ([]json.RawMessage, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]json.RawMessage, 0, len(e.defs))
	for _, def := range e.defs {
		out = append(out, def)
	}
	return out, nil
}

// An applied import runs DDL, so each schema it creates or alters is recorded
// with its definition before and after, the way a schema save is. A schema
// the import leaves as it was is not recorded.
func TestSchemaImport_ApplyIsAuditedPerSchema(t *testing.T) {
	audit := &recordingAuditWriter{}
	compliance.RegisterAuditWriter(audit)
	t.Cleanup(compliance.ClearAuditWriter)

	oldPost := json.RawMessage(`{"name":"post","fields":[{"name":"body","field_type":"text"}]}`)
	eng := &storingEngine{defs: map[string]json.RawMessage{"post": oldPost}}
	admin := uuid.New()

	r := httptest.NewRequest(http.MethodPost, "/api/admin/schemas/import?apply=true", strings.NewReader(
		`{"version":1,"schemas":[`+
			`{"name":"post","fields":[{"name":"title","field_type":"text"}]},`+
			`{"name":"tag","fields":[{"name":"label","field_type":"text"}]}]}`))
	r.RemoteAddr = "198.51.100.11:4100"
	ctx := core.WithTenantID(r.Context(), "acme")
	ctx = context.WithValue(ctx, core.ClaimsKey, &core.AuthClaims{UserID: admin.String(), Roles: []string{"super_admin"}})
	rr := httptest.NewRecorder()
	schemaImportHandler(importHost{eng: eng})(rr, r.WithContext(ctx))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	byName := map[string]compliance.AuditEntry{}
	for _, e := range audit.entries {
		require.Equal(t, "schema.import", e.Action)
		byName[e.ResourceID] = e
	}
	require.Len(t, byName, 2)
	for name, e := range byName {
		assert.Equal(t, "schema", e.ResourceType, name)
		assert.Equal(t, "acme", e.TenantID, name)
		assert.Equal(t, "198.51.100.11", e.IP, name)
		require.IsType(t, &uuid.UUID{}, e.UserID, name)
		assert.Equal(t, admin, *e.UserID.(*uuid.UUID), name)
		assert.JSONEq(t, string(eng.defs[name]), e.AfterJSON, name)
	}
	assert.JSONEq(t, string(oldPost), byName["post"].BeforeJSON)
	assert.Empty(t, byName["tag"].BeforeJSON, "tag did not exist before the import")
}
