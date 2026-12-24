package api

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An empty string in an optional field that is unique, or whose type has no
// empty value, is stored as null on every dialect. The databases disagree
// about it otherwise: one refuses it, one stores it and refuses the second as
// a duplicate, and one reads it as a date in 1900.
func TestContentHandler_StoresAnEmptyOptionalFieldAsNull(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	empty := map[string]any{
		"email": "", "code": "", "alias": "", "backup_email": "", "site": "",
		"external_id": "", "starts_on": "", "starts_at": "",
	}
	filled := map[string]any{
		"email": "ann@example.com", "code": "A1", "alias": "ann", "backup_email": "ann@example.org",
		"site": "https://example.com", "external_id": uuid.NewString(),
		"starts_on": "2026-01-02", "starts_at": "2026-01-02T03:04:05Z",
	}
	with := func(title string, values map[string]any) map[string]any {
		out := map[string]any{"title": title}
		for k, v := range values {
			out[k] = v
		}
		return out
	}

	forEachDialectWithSchemas(t, []string{"contacts"}, func(t *testing.T, fx schemaContentFixture) {
		requireNull := func(t *testing.T, id string) {
			t.Helper()
			got := fx.get(t, "contacts", id)
			require.Equal(t, http.StatusOK, got.Code, got.Body.String())
			data := dataOf(t, got)
			for name := range empty {
				require.Contains(t, data, name)
				assert.Nil(t, data[name], name)
			}
		}

		t.Run("each field on its own, twice", func(t *testing.T) {
			for name := range empty {
				for range 2 {
					rr := fx.create(t, "contacts", map[string]any{"title": name, name: ""})
					assert.Equal(t, http.StatusCreated, rr.Code, "%s: %s", name, rr.Body.String())
				}
			}
		})

		t.Run("create", func(t *testing.T) {
			requireNull(t, createdID(t, fx.create(t, "contacts", with("first", empty))))
			requireNull(t, createdID(t, fx.create(t, "contacts", with("second", empty))))
		})

		t.Run("update clears the value", func(t *testing.T) {
			id := createdID(t, fx.create(t, "contacts", with("third", filled)))
			rr := fx.update(t, "contacts", id, empty)
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			requireNull(t, id)
		})

		t.Run("a projected row", func(t *testing.T) {
			id := uuid.New()
			require.NoError(t, fx.content.store.UpsertContent(fx.ctx, "contacts", id, with("fourth", empty)))
			requireNull(t, id.String())
			require.NoError(t, fx.content.store.UpsertContent(fx.ctx, "contacts", id, with("fourth", empty)))
			requireNull(t, id.String())
		})

		t.Run("a batch", func(t *testing.T) {
			rows, err := fx.content.store.BulkInsert(fx.ctx, "contacts",
				[]map[string]any{with("fifth", empty), with("sixth", empty)})
			require.NoError(t, err)
			require.Len(t, rows, 2)
			for _, row := range rows {
				requireNull(t, row.ID.String())
			}
		})

		t.Run("other text keeps its empty string", func(t *testing.T) {
			id := createdID(t, fx.create(t, "contacts", map[string]any{"title": "seventh", "notes": ""}))
			assert.Equal(t, "", dataOf(t, fx.get(t, "contacts", id))["notes"])
		})

		t.Run("a value still has to be unique", func(t *testing.T) {
			createdID(t, fx.create(t, "contacts", map[string]any{"title": "eighth", "code": "B2"}))
			rr := fx.create(t, "contacts", map[string]any{"title": "ninth", "code": "B2"})
			assert.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		})
	})
}
