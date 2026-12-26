//go:build !mutest

package db_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// TestContentStore_ManyLinksAreWrittenAndReplaced writes a set larger than one
// insert statement carries, with a repeated id, then replaces it with a
// smaller one, on every dialect.
func TestContentStore_ManyLinksAreWrittenAndReplaced(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		fx := newRelationStoreFixture(t, pool)
		topics := []uuid.UUID{fx.ourTopic}
		for range 600 {
			topics = append(topics, fx.insert(t, fx.ctxA, "rta_topics", map[string]any{"name": "many"}))
		}
		sent := append(append([]uuid.UUID{}, topics...), topics[0])
		if err := fx.store.SetRelations(fx.ctxA, "rta_posts", fx.ourPost, relTopicsField, sent); err != nil {
			t.Fatalf("set %d links: %v", len(sent), err)
		}
		if _, total, err := fx.store.ListRelated(fx.ctxA, "rta_posts", fx.ourPost, relTopicsField, 10, 0, true, core.RowReach{All: true}); err != nil || total != len(topics) {
			t.Fatalf("related total = %d, %v, want %d", total, err, len(topics))
		}
		if err := fx.store.SetRelations(fx.ctxA, "rta_posts", fx.ourPost, relTopicsField, topics[:3]); err != nil {
			t.Fatalf("replace links: %v", err)
		}
		if _, total, err := fx.store.ListRelated(fx.ctxA, "rta_posts", fx.ourPost, relTopicsField, 10, 0, true, core.RowReach{All: true}); err != nil || total != 3 {
			t.Fatalf("related total after replace = %d, %v, want 3", total, err)
		}
	})
}

// TestContentStore_LinksOverTheCapAreRefused refuses a set over the per-field
// cap as a validation failure naming the field, before any row is read.
func TestContentStore_LinksOverTheCapAreRefused(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		fx := newRelationStoreFixture(t, pool)
		ids := make([]uuid.UUID, db.MaxLinksPerField+1)
		for i := range ids {
			ids[i] = uuid.New()
		}
		err := fx.store.SetRelations(fx.ctxA, "rta_posts", fx.ourPost, relTopicsField, ids)
		var shaped *core.ContentValueError
		if !errors.As(err, &shaped) || !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("want a validation refusal, got %v", err)
		}
		if len(shaped.Failures) != 1 || shaped.Failures[0].Field != relTopicsField.Name || shaped.Failures[0].Code != "VALIDATION_MAX_LENGTH" {
			t.Fatalf("failures = %+v", shaped.Failures)
		}
	})
}
