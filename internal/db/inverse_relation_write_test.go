package db_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
)

// A has_one or has_many keeps its key on the related table, so a value sent
// under its name has nowhere to go from this side. A value that would change
// what a read returns is refused naming the field, and nothing is stored,
// rather than storing the rest and dropping it.
func TestContentStore_RefusesAValueForAnInverseRelation(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		reg := newTestRegistry(t, pool)
		apply := func(sc *domain.Schema) {
			t.Helper()
			if err := reg.Upsert(ctx, sc); err != nil {
				t.Fatalf("apply %s: %v", sc.Name, err)
			}
			if err := reg.Upsert(ctx, sc); err != nil {
				t.Fatalf("upsert %s: %v", sc.Name, err)
			}
		}
		apply(&domain.Schema{Name: "irw_authors", Fields: []domain.SchemaField{{Name: "name", FieldType: "text"}}})
		apply(&domain.Schema{Name: "irw_tags", Fields: []domain.SchemaField{{Name: "name", FieldType: "text"}}})
		apply(&domain.Schema{
			Name: "irw_posts",
			Fields: []domain.SchemaField{
				{Name: "title", FieldType: "text"},
				{Name: "author", FieldType: "relation", RelationType: domain.RelBelongsTo, RelationTo: "irw_authors"},
				{Name: "editor", FieldType: "relation", RelationType: domain.RelHasOne, RelationTo: "irw_authors"},
				{Name: "readers", FieldType: "relation", RelationType: domain.RelHasMany, RelationTo: "irw_authors"},
				{Name: "tags", FieldType: "relation", RelationType: domain.RelManyToMany, RelationTo: "irw_tags"},
			},
		})

		store := db.NewContentStore(pool, reg.Source())
		author, err := store.Insert(ctx, "irw_authors", map[string]any{"name": "a"})
		if err != nil {
			t.Fatalf("insert author: %v", err)
		}

		post, err := store.Insert(ctx, "irw_posts", map[string]any{
			"title":  "t",
			"author": author.ID.String(),
			"tags":   []any{},
		})
		if err != nil {
			t.Fatalf("insert: %v", err)
		}
		// The belongs_to beside the many_to_many has to land, read back from
		// the table rather than from the echo of the input.
		stored, err := store.GetByID(ctx, "irw_posts", post.ID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		// MSSQL hands a UNIQUEIDENTIFIER back upper-cased.
		if got, _ := stored.Data["author_id"].(string); !strings.EqualFold(got, author.ID.String()) {
			t.Fatalf("author_id = %q, data = %v", got, stored.Data)
		}

		for field, value := range map[string]any{"editor": author.ID.String(), "readers": []any{author.ID.String()}} {
			if _, err := store.Insert(ctx, "irw_posts", map[string]any{"title": "refused", field: value}); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("insert with %s: err = %v, want a validation error", field, err)
			}
			if _, err := store.Update(ctx, "irw_posts", post.ID, map[string]any{"title": "refused", field: value}, post.UpdatedAt); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("update with %s: err = %v, want a validation error", field, err)
			}
		}
		rows, err := store.List(ctx, "irw_posts", 10, 0, nil)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(rows) != 1 || rows[0].Data["title"] != "t" {
			t.Fatalf("stored rows = %v, want the one post unchanged", rows)
		}
	})
}
