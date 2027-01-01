package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// batchLocalizer is recordingLocalizer with a page call. It answers each
// entry as Localize does and counts its page calls, or answers short on
// demand.
type batchLocalizer struct {
	recordingLocalizer
	pages []int
	short bool
}

func (b *batchLocalizer) LocalizeAll(ctx context.Context, schema string, entryIDs []string, locale string, data []map[string]any) ([]map[string]any, []string, error) {
	b.pages = append(b.pages, len(entryIDs))
	out := make([]map[string]any, 0, len(data))
	resolved := make([]string, 0, len(data))
	for i := range data {
		r := recordingLocalizer{fail: b.fail}
		d, loc, err := r.Localize(ctx, schema, entryIDs[i], locale, data[i])
		if err != nil {
			return nil, nil, err
		}
		out = append(out, d)
		resolved = append(resolved, loc)
	}
	if b.short {
		return out[:len(out)-1], resolved[:len(resolved)-1], nil
	}
	return out, resolved, nil
}

func cursorRows(t *testing.T, rr *httptest.ResponseRecorder) []localizedRow {
	t.Helper()
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var page struct {
		Data []localizedRow `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &page), rr.Body.String())
	return page.Data
}

// A localizer that answers a page at once is asked once per list or cursor
// page, never once per entry, and the page reads as the per-entry path
// serves it.
func TestContentHandler_List_LocalizesAPageInOneCall(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes"}, func(t *testing.T, base schemaContentFixture) {
		fx := newLocalizedFixture(t, base)
		createdID(t, fx.create(t, "notes", map[string]any{"title": "Second", "body": "second"}))
		batch := &batchLocalizer{}
		fx.provider.l = batch

		for name, read := range map[string]func() []localizedRow{
			"list":   func() []localizedRow { return decodeRows(t, fx.list(t, fx.localized, "?locale=fr", nil)) },
			"cursor": func() []localizedRow { return cursorRows(t, fx.cursor(t, fx.localized, "?locale=fr", nil)) },
		} {
			batch.pages, batch.ids = nil, nil
			rows := read()
			require.Len(t, rows, 2, name)
			for _, row := range rows {
				assert.Equal(t, "premier", row.Data["body"], name)
				require.NotNil(t, row.ResolvedLocale, name)
				assert.Equal(t, "fr", *row.ResolvedLocale, name)
			}
			assert.Equal(t, []int{2}, batch.pages, "%s: one call for the page", name)
			assert.Empty(t, batch.ids, "%s: no call per entry", name)
		}

		batch.short = true
		rr := fx.list(t, fx.localized, "?locale=fr", nil)
		assert.Equal(t, http.StatusServiceUnavailable, rr.Code, "a page answered short is a localizer failure")
	})
}
