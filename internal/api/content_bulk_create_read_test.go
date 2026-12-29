package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A bulk create answers each row as a read returns it: the values the
// database filled in, a relation under its column name and every type as the
// column gives it back. The batch mixes rows that set every field, rows that
// set a few and rows that send nulls, so its rows go out in several
// statements of different column lists.
func TestContentHandler_BulkCreateAnswersEachRowAsGetReadsIt(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachDialectWithSchemas(t, []string{"operators"}, func(t *testing.T, fx schemaContentFixture) {
		owner := createdID(t, fx.create(t, "op_owners", map[string]any{"name": "owner"}))
		items := make([]map[string]any, 0, 75)
		for i := range 75 {
			switch i % 3 {
			case 0:
				items = append(items, map[string]any{
					"title": fmt.Sprintf("full %d", i), "notes": "<p>notes</p>", "mail": "ann@example.com",
					"link": "https://example.com", "code": uuid.NewString(), "score": 1.5 + float64(i),
					"rank": i, "price": "12.50", "live": true, "day": "2026-12-25",
					"at": "2026-12-25T06:00:00Z", "owner": owner, "photo": "photo.png",
					"meta": map[string]any{"k": []any{1, "two"}}, "secret": "kept", "_status": "published",
				})
			case 1:
				items = append(items, map[string]any{"title": fmt.Sprintf("sparse %d", i)})
			default:
				items = append(items, map[string]any{"title": fmt.Sprintf("nulls %d", i), "rank": nil, "meta": nil, "live": false})
			}
		}
		rr := fx.send(t, fx.ctx, http.MethodPost, "/api/v1/content/op_items/bulk", map[string]string{"schema": "op_items"},
			map[string]any{"items": items}, fx.content.BulkCreate)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		var created []map[string]any
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &created))
		require.Len(t, created, len(items))

		for i, row := range created {
			id, ok := row["id"].(string)
			require.True(t, ok, "row %d has no id", i)
			got := fx.get(t, "op_items", id)
			require.Equal(t, http.StatusOK, got.Code, got.Body.String())
			var read map[string]any
			require.NoError(t, json.Unmarshal(got.Body.Bytes(), &read))
			// The written row carries its id inside the data as well, the way
			// the after-create event does. GET does not repeat it there.
			data, ok := read["data"].(map[string]any)
			require.True(t, ok, got.Body.String())
			data["id"] = id
			assert.Equal(t, read, row, "row %d answers as GET reads it", i)
			assert.Equal(t, items[i]["title"], data["title"], "row %d is answered in the order it was sent", i)
		}
	})
}
