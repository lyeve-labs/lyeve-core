package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// tableMisses answers a name inner does not hold with core.ErrNotFound, the
// way an engine that keeps its definitions in a table answers a missing row,
// rather than with core.ErrSchemaNotFound.
type tableMisses struct{ core.SchemaSource }

func (s tableMisses) GetByName(ctx context.Context, name string) (*core.Schema, error) {
	sc, err := s.SchemaSource.GetByName(ctx, name)
	if errors.Is(err, core.ErrSchemaNotFound) {
		return nil, core.ErrNotFound
	}
	return sc, err
}

// errorText is the message a JSON error answer carries.
func errorText(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body), rr.Body.String())
	return body.Error
}

// A name the source answers with either public not-found sentinel is a
// content type that does not exist, not a definition that failed to load.
func TestSchemaCatalog_GetAnswersAMissAsNotFound(t *testing.T) {
	for name, src := range map[string]core.SchemaSource{
		"public not found": newFakeSchemaSource(&core.Schema{Name: "blog"}),
		"schema not found": &fakeSchemaSource{err: core.ErrSchemaNotFound},
	} {
		catalog := &schemaCatalog{source: src}
		req := contentReq(httptest.NewRequest(http.MethodGet, "/api/v1/schemas/nosuch", nil), map[string]string{"name": "nosuch"})
		rr := httptest.NewRecorder()
		catalog.Get(rr, req)
		require.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", name, rr.Body.String())
		assert.Equal(t, "content type not found", errorText(t, rr), name)
	}
}

// A ?fields= read of a type the source does not hold answers that the type
// was not found, whichever way the source says so.
func TestContentHandler_ReadFieldsAnswersAMissAsNotFound(t *testing.T) {
	for name, src := range map[string]core.SchemaSource{
		"public not found": newFakeSchemaSource(),
		"schema not found": &fakeSchemaSource{err: core.ErrSchemaNotFound},
		"kernel not found": catalogSource{},
		"no definition":    &fakeSchemaSource{schemas: map[string]*core.Schema{"nosuch": nil}},
	} {
		h := &ContentHandler{schemas: src}
		req := contentReq(httptest.NewRequest(http.MethodGet, "/api/v1/content/nosuch?fields=title", nil), map[string]string{"schema": "nosuch"})
		rr := httptest.NewRecorder()
		_, ok := h.readFields(rr, req, "nosuch", nil)
		require.False(t, ok, name)
		require.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", name, rr.Body.String())
		assert.Equal(t, "content type not found", errorText(t, rr), name)
	}
}

// A field mask on a type the source does not hold keeps the names the rule
// gave, since no read of the type can succeed.
func TestContentHandler_HiddenFieldsKeepsTheMaskOnAMiss(t *testing.T) {
	h := &ContentHandler{perms: fakeProvider{schemaMask{"gone": {"secret"}}}}
	req := contentReq(httptest.NewRequest(http.MethodGet, "/", nil), nil)
	hidden, err := h.hiddenFieldsBy(req, newFakeSchemaSource(), "gone")
	require.NoError(t, err)
	assert.Equal(t, core.HiddenFields{"secret": {}}, hidden)
}

// A populate or wildcard read through a relation into a deleted type leaves
// that relation out when the source answers the miss with core.ErrNotFound.
func TestContentHandler_PopulateIntoADeletedTypeIsLeftOutOnATableMiss(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"shelves"}, func(t *testing.T, fx schemaContentFixture) {
		fx.content.schemas = tableMisses{fx.content.schemas}
		shelf := createdID(t, fx.create(t, "shelves", map[string]any{"name": "s"}))
		book := createdID(t, fx.create(t, "books", map[string]any{"title": "b", "shelves": shelf}))
		require.NoError(t, fx.eng.Delete(fx.ctx, "shelves"))

		for _, query := range []string{"populate=shelves", "populate=*", "depth=2"} {
			rr := fx.send(t, fx.ctx, http.MethodGet, "/api/v1/content/books/"+book+"?"+query,
				map[string]string{"schema": "books", "id": book}, nil, fx.content.Get)
			require.Equal(t, http.StatusOK, rr.Code, "%s: %s", query, rr.Body.String())
			_, populated := dataOf(t, rr)["shelves"].(map[string]any)
			assert.False(t, populated, query)

			rr = fx.listBooks(t, query)
			require.Equal(t, http.StatusOK, rr.Code, "list %s: %s", query, rr.Body.String())
		}
	})
}

// Delivery answers a type the source answers with core.ErrNotFound as a
// type that does not exist, and leaves out a relation into one.
func TestDelivery_TableMissIsNotFoundAndLeftOut(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"delivery"}, func(t *testing.T, fx schemaContentFixture) {
		rg := newDeliveryRig(t, fx, func(_ *config.Config, src *deliverySource) {
			src.inner = tableMisses{src.inner}
		})
		for _, path := range []string{"/api/v1/delivery/nosuch", "/api/v1/delivery/nosuch/" + uuid.NewString()} {
			rr := rg.get(t, deliveryHostA, path, nil)
			require.Equal(t, http.StatusNotFound, rr.Code, path)
			assert.Equal(t, "not found", errorText(t, rr), path)
		}

		author := rg.post(t, "t1", "dl_people", "published", map[string]any{"name": "Ada"})
		id := rg.post(t, "t1", "dl_posts", "published", map[string]any{"title": "t", "author": author})
		require.NoError(t, fx.eng.Delete(fx.ctx, "dl_people"))
		for _, q := range []string{"", "?depth=2"} {
			for _, path := range []string{deliveryPostsPath, deliveryPostsPath + "/" + id} {
				rr := rg.get(t, deliveryHostA, path+q, nil)
				require.Equal(t, http.StatusOK, rr.Code, "%s: %s", path+q, rr.Body.String())
				assert.NotContains(t, rr.Body.String(), "Ada", path+q)
				assert.NotContains(t, rr.Body.String(), author, path+q)
			}
		}
	})
}
