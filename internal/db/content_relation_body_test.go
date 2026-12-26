package db_test

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// Every write that takes entry data treats the relations that keep nothing
// on the row alike: a many_to_many set is written with the row, and a has_one
// or has_many value is accepted when it equals what a read returns and
// refused otherwise. These are the writes a plugin reaches through the host,
// which the content routes never call.

var rbTags = domain.SchemaField{Name: "tags", FieldType: "relation", RelationType: domain.RelManyToMany, RelationTo: "rb_tags"}

type relationBodyFixture struct {
	store      *db.ContentStore
	tag1, tag2 uuid.UUID
}

func newRelationBodyFixture(t *testing.T, pool db.DB) relationBodyFixture {
	t.Helper()
	ctx := context.Background()
	reg := newTestRegistry(t, pool)
	for _, sc := range []*domain.Schema{
		{Name: "rb_tags", Fields: []domain.SchemaField{{Name: "name", FieldType: "text"}}},
		{Name: "rb_posts", Fields: []domain.SchemaField{
			{Name: "title", FieldType: "text"},
			rbTags,
			{Name: "notes", FieldType: "relation", RelationType: domain.RelHasMany, RelationTo: "rb_notes"},
			{Name: "top", FieldType: "relation", RelationType: domain.RelHasOne, RelationTo: "rb_notes"},
			{Name: "see_also", FieldType: "relation", RelationType: domain.RelManyToMany, RelationTo: "rb_posts"},
		}},
		{Name: "rb_notes", WithDraftPublish: true, Fields: []domain.SchemaField{
			{Name: "body", FieldType: "text"},
			{Name: "post", FieldType: "relation", RelationType: domain.RelBelongsTo, RelationTo: "rb_posts"},
		}},
	} {
		if err := reg.Upsert(ctx, sc); err != nil {
			t.Fatalf("apply %s: %v", sc.Name, err)
		}
	}
	fx := relationBodyFixture{store: db.NewContentStore(pool, reg.Source())}
	for i, name := range []string{"one", "two"} {
		c, err := fx.store.Insert(ctx, "rb_tags", map[string]any{"name": name})
		if err != nil {
			t.Fatalf("insert tag: %v", err)
		}
		if i == 0 {
			fx.tag1 = c.ID
		} else {
			fx.tag2 = c.ID
		}
	}
	return fx
}

func (fx relationBodyFixture) tags(t *testing.T, post uuid.UUID) []string {
	t.Helper()
	items, _, err := fx.store.ListRelated(context.Background(), "rb_posts", post, rbTags, 50, 0, true, core.RowReach{All: true})
	if err != nil {
		t.Fatalf("list tags: %v", err)
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, strings.ToLower(it.ID.String()))
	}
	sort.Strings(out)
	return out
}

func sortedIDs(ids ...uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	sort.Strings(out)
	return out
}

// refusedAs reports whether err is the validation refusal naming field
// under code.
func refusedAs(err error, field, code string) bool {
	var refused *core.ContentValueError
	if !errors.Is(err, domain.ErrValidation) || !errors.As(err, &refused) || len(refused.Failures) != 1 {
		return false
	}
	return refused.Failures[0].Field == field && refused.Failures[0].Code == code
}

func TestContentStore_EveryWritePathTreatsToManyAlike(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		fx := newRelationBodyFixture(t, pool)

		type writer func(id uuid.UUID, data map[string]any) error
		paths := map[string]writer{
			"InsertWithID": func(id uuid.UUID, data map[string]any) error {
				_, err := fx.store.InsertWithID(ctx, "rb_posts", id, data)
				return err
			},
			"UpsertContent": func(id uuid.UUID, data map[string]any) error {
				return fx.store.UpsertContent(ctx, "rb_posts", id, data)
			},
			"ProjectContent": func(id uuid.UUID, data map[string]any) error {
				return fx.store.ProjectContent(ctx, "rb_posts", id, data, time.Now())
			},
		}
		for name, write := range paths {
			t.Run(name, func(t *testing.T) {
				post := uuid.New()
				if err := write(post, map[string]any{
					"title": "new", "tags": []any{fx.tag1.String(), map[string]any{"id": fx.tag2.String()}},
					"notes": []any{}, "top": nil,
				}); err != nil {
					t.Fatalf("new row: %v", err)
				}
				if got := fx.tags(t, post); !equal(got, sortedIDs(fx.tag1, fx.tag2)) {
					t.Fatalf("tags after the new row = %v", got)
				}

				refused := uuid.New()
				if err := write(refused, map[string]any{"title": "x", "notes": []any{uuid.NewString()}}); !refusedAs(err, "notes", "VALIDATION_RELATION_NOT_WRITABLE") {
					t.Fatalf("new row with notes pointing elsewhere: err = %v", err)
				}
				if err := write(refused, map[string]any{"title": "x", "tags": []any{map[string]any{"name": "no id"}}}); !refusedAs(err, "tags", "VALIDATION_UUID") {
					t.Fatalf("new row with a tag without an id: err = %v", err)
				}
				// A type related to itself has no pivot, so the field keeps no links.
				if err := write(refused, map[string]any{"title": "x", "see_also": []any{}}); !refusedAs(err, "see_also", "VALIDATION_RELATION_SELF_LINK") {
					t.Fatalf("new row with a link to its own type: err = %v", err)
				}
				if _, err := fx.store.GetByID(ctx, "rb_posts", refused); !errors.Is(err, domain.ErrNotFound) {
					t.Fatalf("a refused new row was stored: err = %v", err)
				}

				if name == "InsertWithID" {
					return
				}
				// The same id again takes the update branch of the upsert.
				if err := write(post, map[string]any{"title": "again", "tags": []any{fx.tag2.String()}}); err != nil {
					t.Fatalf("existing row: %v", err)
				}
				if got := fx.tags(t, post); !equal(got, sortedIDs(fx.tag2)) {
					t.Fatalf("tags after the update = %v", got)
				}
				if err := write(post, map[string]any{"title": "refused", "notes": []any{uuid.NewString()}}); !refusedAs(err, "notes", "VALIDATION_RELATION_NOT_WRITABLE") {
					t.Fatalf("existing row with notes pointing elsewhere: err = %v", err)
				}
				if err := write(post, map[string]any{"title": "refused", "see_also": []any{post.String()}}); !refusedAs(err, "see_also", "VALIDATION_RELATION_SELF_LINK") {
					t.Fatalf("existing row with a link to its own type: err = %v", err)
				}
				got, err := fx.store.GetByID(ctx, "rb_posts", post)
				if err != nil || got.Data["title"] != "again" {
					t.Fatalf("a refused update changed the row: %v, %v", got, err)
				}
			})
		}
	})
}

// A reader that cannot see drafts reads only the published entries pointing
// back, so both what such a reader and what a draft reader gets are values
// that change nothing.
func TestContentStore_InverseValueComparesWithWhatAReadReturns(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		fx := newRelationBodyFixture(t, pool)
		post, err := fx.store.Insert(ctx, "rb_posts", map[string]any{"title": "p"})
		if err != nil {
			t.Fatalf("insert post: %v", err)
		}
		published, err := fx.store.Insert(ctx, "rb_notes", map[string]any{"body": "pub", "post": post.ID.String(), "_status": "published"})
		if err != nil {
			t.Fatalf("insert published note: %v", err)
		}
		draft, err := fx.store.Insert(ctx, "rb_notes", map[string]any{"body": "draft", "post": post.ID.String(), "_status": "draft"})
		if err != nil {
			t.Fatalf("insert draft note: %v", err)
		}
		update := func(data map[string]any) error {
			_, err := fx.store.Update(ctx, "rb_posts", post.ID, data, time.Time{})
			return err
		}
		for name, data := range map[string]map[string]any{
			"every entry pointing back":     {"notes": []any{draft.ID.String(), published.ID.String()}},
			"the published entries":         {"notes": []any{map[string]any{"id": published.ID.String()}}},
			"the newest published has_one":  {"top": map[string]any{"id": published.ID.String()}},
			"a populated has_one as its id": {"top": published.ID.String()},
		} {
			if err := update(data); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
		for name, data := range map[string]map[string]any{
			"the draft alone": {"notes": []any{draft.ID.String()}},
			"none":            {"notes": []any{}},
			"has_one null":    {"top": nil},
			"has_one a list":  {"top": []any{published.ID.String()}},
		} {
			field := "notes"
			code := "VALIDATION_RELATION_NOT_WRITABLE"
			if _, ok := data["top"]; ok {
				field = "top"
			}
			if name == "has_one a list" {
				code = "VALIDATION_UUID"
			}
			if err := update(data); !refusedAs(err, field, code) {
				t.Errorf("%s: err = %v, want %s on %s", name, err, code, field)
			}
		}
	})
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
