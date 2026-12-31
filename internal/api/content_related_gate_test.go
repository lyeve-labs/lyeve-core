package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// The entries of a type that is not read over REST, or that a before_request
// subscriber refuses, are in no answer about another type: not in a relation's
// entries, not in a populated entry, and not in what a filter through the
// relation matches.
func TestContentHandler_RelatedType_AnswersOnItsOwnGate(t *testing.T) {
	refuse := func(h *ContentHandler, _ schemaContentFixture, _ *testing.T) {
		h.hooks = hooks.NewRegistry()
		h.hooks.Register("topics", hooks.BeforeRequest, func(_ context.Context, e hooks.Event) error {
			if e.Method != "list" {
				return nil
			}
			return errors.New("refused")
		})
	}
	narrow := func(mode core.TransportMode) func(*ContentHandler, schemaContentFixture, *testing.T) {
		return func(_ *ContentHandler, fx schemaContentFixture, t *testing.T) {
			fx.narrowREST(t, "topics", mode)
			t.Cleanup(func() { fx.narrowREST(t, "topics", core.TransportReadWrite) })
		}
	}
	forEachDialectWithSchemas(t, []string{"essays"}, func(t *testing.T, fx schemaContentFixture) {
		topic := fx.createStatus(t, "topics", "published", map[string]any{"name": "Go"})
		essay := fx.createStatus(t, "essays", "published", map[string]any{"title": "first"})
		params := map[string]string{"schema": "essays", "id": essay, "field": "topics"}
		base := "/api/v1/content/essays"
		require.Equal(t, http.StatusNoContent, fx.send(t, fx.ctx, http.MethodPut, base+"/"+essay+"/relations/topics", params,
			map[string]any{"ids": []string{topic}}, fx.content.SetRelations).Code)

		for _, tc := range []struct {
			name      string
			set       func(*ContentHandler, schemaContentFixture, *testing.T)
			relations int
			served    bool
		}{
			{"served", func(*ContentHandler, schemaContentFixture, *testing.T) {}, http.StatusOK, true},
			{"read only", narrow(core.TransportReadOnly), http.StatusOK, true},
			{"off", narrow(core.TransportOff), http.StatusNotFound, false},
			{"write only", narrow(core.TransportWriteOnly), http.StatusMethodNotAllowed, false},
			{"refused by a subscriber", refuse, http.StatusForbidden, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := *fx.content
				tc.set(&h, fx, t)
				rr := fx.send(t, fx.ctx, http.MethodGet, base+"/"+essay+"/relations/topics", params, nil, h.ListRelations)
				assert.Equal(t, tc.relations, rr.Code, rr.Body.String())
				assert.Equal(t, tc.served, strings.Contains(rr.Body.String(), topic), "the relation's entries")

				wired := fx
				wired.content = &h
				_, held := wired.populated(t, "essays", essay, "topics")["topics"]
				assert.Equal(t, tc.served, held, "populate")

				filter := http.StatusBadRequest
				if tc.served {
					filter = http.StatusOK
				}
				rr = fx.send(t, fx.ctx, http.MethodGet, base+"?filters[topics.name]=Go", map[string]string{"schema": "essays"}, nil, h.List)
				assert.Equal(t, filter, rr.Code, "filter: %s", rr.Body.String())
			})
		}
	})
}

// A read asks a subscriber once for each type it reaches, however many parts of
// the request reach it, and never a second time for the type in the path. A
// subscriber that counts reads counts each once.
func TestContentHandler_RelatedType_AsksBeforeRequestOnce(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"essays"}, func(t *testing.T, fx schemaContentFixture) {
		topic := fx.createStatus(t, "topics", "published", map[string]any{"name": "Go"})
		essay := fx.createStatus(t, "essays", "published", map[string]any{"title": "first"})
		params := map[string]string{"schema": "essays", "id": essay, "field": "topics"}
		const base = "/api/v1/content/essays"
		require.Equal(t, http.StatusNoContent, fx.send(t, fx.ctx, http.MethodPut, base+"/"+essay+"/relations/topics", params,
			map[string]any{"ids": []string{topic}}, fx.content.SetRelations).Code)

		var asked []string
		h := *fx.content
		h.hooks = hooks.NewRegistry()
		h.hooks.Register("*", hooks.BeforeRequest, func(_ context.Context, e hooks.Event) error {
			asked = append(asked, e.Schema+" "+e.Method)
			return nil
		})
		const filter = "?filters[topics.name]=Go"
		for _, tc := range []struct {
			name, target string
			serve        http.HandlerFunc
			asks         []string
		}{
			{"list", base + filter + "&populate=topics", h.List, []string{"essays list", "topics list"}},
			{"aggregate", base + "/aggregate" + filter, h.Aggregate, []string{"essays list", "topics list"}},
			{"get", base + "/" + essay + "?populate=topics", h.Get, []string{"essays get", "topics list"}},
			{"relation", base + "/" + essay + "/relations/topics", h.ListRelations, []string{"essays list", "topics list"}},
			{"list alone", base, h.List, []string{"essays list"}},
		} {
			asked = nil
			rr := fx.send(t, fx.ctx, http.MethodGet, tc.target, params, nil, tc.serve)
			assert.Equal(t, http.StatusOK, rr.Code, "%s: %s", tc.name, rr.Body.String())
			assert.Equal(t, tc.asks, asked, tc.name)
		}

		asked = nil
		assert.True(t, h.relatedGate(httptest.NewRequest(http.MethodGet, base, nil).WithContext(fx.ctx), "essays")("Essays"))
		assert.Empty(t, asked, "a relation of the listed type to itself asked again")

		// The relation points at its own type from here on.
		sc, err := fx.eng.GetByName(fx.ctx, "essays")
		require.NoError(t, err)
		for i := range sc.Fields {
			if sc.Fields[i].Name == "topics" {
				sc.Fields[i].RelationTo = "essays"
			}
		}
		fx.send(t, fx.ctx, http.MethodGet, base+"/"+essay+"/relations/topics", params, nil, h.ListRelations)
		assert.Equal(t, []string{"essays list"}, asked)
	})
}

// Public delivery leaves out a related type that a subscriber refuses, as it
// refuses that type's own list.
func TestDelivery_PopulateAsksTheRelatedTypesSubscribers(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"delivery"}, func(t *testing.T, fx schemaContentFixture) {
		rg := newDeliveryRig(t, fx, nil)
		author := rg.post(t, "t1", "dl_people", "published", map[string]any{"name": "Ada"})
		id := rg.post(t, "t1", "dl_posts", "published", map[string]any{"title": "t", "author": author})
		served := rg.get(t, deliveryHostA, deliveryPostsPath+"?populate=author", nil)
		require.Contains(t, served.Body.String(), "Ada")
		require.Contains(t, served.Header().Get("Cache-Control"), "public")

		rg.hooks.Register("dl_people", hooks.BeforeRequest, func(context.Context, hooks.Event) error { return errors.New("refused") })
		require.Equal(t, http.StatusForbidden, rg.get(t, deliveryHostA, "/api/v1/delivery/dl_people", nil).Code)
		for _, path := range []string{deliveryPostsPath, deliveryPostsPath + "/" + id} {
			rr := rg.get(t, deliveryHostA, path+"?populate=author", nil)
			assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.NotContains(t, rr.Body.String(), "Ada", path)
			assert.Contains(t, rr.Header().Get("Cache-Control"), "no-store", "a refusal went to a shared cache")
		}
	})
}
