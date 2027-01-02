package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/hooks"
)

// A before-create hook that refuses an entry answers 422 and nothing is
// stored. In a bulk create one refused entry refuses them all, and the answer
// never carries the hook's own words.
func TestContentHandler_ABeforeCreateHookRefusesTheWrite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachDialectWithSchemas(t, []string{"ledgers"}, func(t *testing.T, fx schemaContentFixture) {
		fx.content.hooks.Register("ledgers", hooks.BeforeCreate, func(_ context.Context, e hooks.Event) error {
			if e.Data["ref_no"] == int64(2) {
				return errors.New("ref_no 2 is reserved")
			}
			return nil
		})
		params := map[string]string{"schema": "ledgers"}

		one := fx.create(t, "ledgers", map[string]any{"ref_no": 2})
		assert.Equal(t, http.StatusUnprocessableEntity, one.Code, one.Body.String())
		bulk := fx.send(t, fx.ctx, http.MethodPost, "/api/v1/content/ledgers/bulk", params,
			map[string]any{"items": []map[string]any{{"ref_no": 1}, {"ref_no": 2}}}, fx.content.BulkCreate)
		assert.Equal(t, http.StatusUnprocessableEntity, bulk.Code, bulk.Body.String())
		for _, body := range []string{one.Body.String(), bulk.Body.String()} {
			assert.Contains(t, body, "blocked by pre-create hook")
			assert.NotContains(t, body, "reserved")
		}
		require.Zero(t, fx.rowCount(t, "ledgers"), "a refused create stored a row")

		allowed := fx.create(t, "ledgers", map[string]any{"ref_no": 1})
		assert.Equal(t, http.StatusCreated, allowed.Code, allowed.Body.String())
	})
}
