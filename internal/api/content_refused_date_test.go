package api

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A date the database refuses is the caller's to correct, so a create and a
// save that carry one answer 422 on every database, never the 503 that asks
// for the same request again.
func TestContentHandler_RefusedDateIs422(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachDialectWithSchemas(t, []string{"contacts"}, func(t *testing.T, fx schemaContentFixture) {
		id := createdID(t, fx.create(t, "contacts", map[string]any{"title": "kept"}))
		for _, field := range []string{"starts_on", "starts_at"} {
			for _, text := range []string{"hello", "2026-13-45"} {
				rr := fx.create(t, "contacts", map[string]any{"title": "refused", field: text})
				assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, "create %s=%q: %s", field, text, rr.Body.String())
				rr = fx.put(t, fx.content, "contacts", id, map[string]any{field: text})
				assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, "save %s=%q: %s", field, text, rr.Body.String())
			}
		}
	})
}
