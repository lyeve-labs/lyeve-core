//go:build !mutest

package api

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// The cursor route served up to 1,000 rows, five times the list's ceiling,
// and turned a larger limit into 20. It answers the list's page size.
func TestContentHandler_CursorLimitIsClampedToTheListMaximum(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes"}, func(t *testing.T, fx schemaContentFixture) {
		items := make([]map[string]any, contentListMaxLimit+1)
		for i := range items {
			items[i] = map[string]any{"title": fmt.Sprintf("n%d", i), "body": "b"}
		}
		params := map[string]string{"schema": "notes"}
		rr := fx.send(t, fx.ctx, http.MethodPost, "/api/v1/content/notes/bulk", params,
			map[string]any{"items": items}, fx.content.BulkCreate)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

		for _, limit := range []int{1000, 5000} {
			path := fmt.Sprintf("/api/v1/content/notes/cursor?limit=%d", limit)
			got := cursorIDs(t, fx.send(t, fx.ctx, http.MethodGet, path, params, nil, fx.content.ListCursor))
			require.Equal(t, contentListMaxLimit, len(got), "limit=%d", limit)
		}
	})
}
