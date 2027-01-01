package schemaimport

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// listCheckingEngine refuses a has_one or has_many whose stored target has no
// key to read it by, in a preview and in an apply, as a save does. One that is
// stored already is not read again.
type listCheckingEngine struct{ *fakeEngine }

func (e listCheckingEngine) stored(name string) *domain.Schema {
	raw, ok := e.fakeEngine.stored[name]
	if !ok {
		return nil
	}
	var s domain.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil
	}
	return &s
}

func (e listCheckingEngine) refuse(name string, def json.RawMessage) error {
	var next domain.Schema
	if err := json.Unmarshal(def, &next); err != nil {
		return err
	}
	held := map[string]bool{}
	if prev := e.stored(name); prev != nil {
		for _, f := range prev.Fields {
			held[f.Name] = true
		}
	}
	for _, f := range next.Fields {
		if f.RelationType != domain.RelHasMany && f.RelationType != domain.RelHasOne || held[f.Name] {
			continue
		}
		target := e.stored(f.RelationTo)
		if f.RelationTo == name {
			target = &next
		}
		if target == nil {
			continue
		}
		if _, ok := core.InverseKey(name, f, target); !ok {
			return fmt.Errorf("%w: field %q of %q cannot read its entries", core.ErrValidation, f.Name, name)
		}
	}
	return nil
}

func (e listCheckingEngine) PreviewDDL(ctx context.Context, name string, def json.RawMessage) ([]core.DDLStatement, error) {
	if err := e.refuse(name, def); err != nil {
		return nil, err
	}
	return e.fakeEngine.PreviewDDL(ctx, name, def)
}

func (e listCheckingEngine) Apply(ctx context.Context, name string, def json.RawMessage) error {
	if err := e.refuse(name, def); err != nil {
		return err
	}
	return e.fakeEngine.Apply(ctx, name, def)
}

func typeOf(name string, relations ...domain.SchemaField) domain.Schema {
	s := textSchema(name)
	s.Fields = append(s.Fields, relations...)
	return s
}

// A has_many reads a key the other type of the import gains, so it is applied
// after that key whatever the names of the two are, and a type is applied no
// more often than that takes.
func TestApplyBundle_AppliesAKeyBeforeTheListThatReadsIt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stored  []domain.Schema
		bundle  []domain.Schema
		applied []string
	}{
		{
			name: "a new pair, the listing type first by name",
			bundle: []domain.Schema{
				typeOf("author", relationField("pinned", "post", domain.RelBelongsTo), relationField("posts", "post", domain.RelHasMany)),
				typeOf("post", relationField("author", "author", domain.RelBelongsTo)),
			},
			applied: []string{"post", "author", "post", "author"},
		},
		{
			name: "a new pair, the listing type last by name",
			bundle: []domain.Schema{
				typeOf("shelf", relationField("pinned", "loan", domain.RelBelongsTo), relationField("loans", "loan", domain.RelHasMany)),
				typeOf("loan", relationField("shelf", "shelf", domain.RelBelongsTo)),
			},
			applied: []string{"shelf", "loan", "loan", "shelf"},
		},
		{
			name: "two new types that list each other",
			bundle: []domain.Schema{
				typeOf("author", relationField("pinned", "post", domain.RelBelongsTo), relationField("posts", "post", domain.RelHasMany)),
				typeOf("post", relationField("author", "author", domain.RelBelongsTo), relationField("pinned_by", "author", domain.RelHasOne)),
			},
			applied: []string{"post", "author", "post", "author", "post"},
		},
		{
			name:   "a stored type that gains both toward a new type",
			stored: []domain.Schema{typeOf("author")},
			bundle: []domain.Schema{
				typeOf("author", relationField("pinned", "post", domain.RelBelongsTo), relationField("posts", "post", domain.RelHasMany)),
				typeOf("post", relationField("author", "author", domain.RelBelongsTo)),
			},
			applied: []string{"post", "author", "post", "author"},
		},
		{
			name:   "a pair an import left without its relations",
			stored: []domain.Schema{typeOf("author"), typeOf("post")},
			bundle: []domain.Schema{
				typeOf("author", relationField("pinned", "post", domain.RelBelongsTo), relationField("posts", "post", domain.RelHasMany)),
				typeOf("post", relationField("author", "author", domain.RelBelongsTo)),
			},
			applied: []string{"post", "author"},
		},
		{
			name:   "a new type that lists a stored one which gains the key",
			stored: []domain.Schema{typeOf("post")},
			bundle: []domain.Schema{
				typeOf("author", relationField("posts", "post", domain.RelHasMany)),
				typeOf("post", relationField("author", "author", domain.RelBelongsTo)),
			},
			applied: []string{"author", "post", "author"},
		},
		{
			name: "a new pair with one relation",
			bundle: []domain.Schema{
				typeOf("author", relationField("posts", "post", domain.RelHasMany)),
				typeOf("post", relationField("author", "author", domain.RelBelongsTo)),
			},
			applied: []string{"author", "post"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := listCheckingEngine{newFakeEngine(tc.stored...)}
			_, err := ApplyBundle(context.Background(), eng, &Bundle{Schemas: tc.bundle})
			require.NoError(t, err)
			assert.Equal(t, tc.applied, eng.applied)
			for _, want := range tc.bundle {
				assert.Equal(t, want.Fields, eng.stored(want.Name).Fields, "%s ends with every field", want.Name)
			}

			eng.applied = nil
			plan, err := ApplyBundle(context.Background(), eng, &Bundle{Schemas: tc.bundle})
			require.NoError(t, err)
			assert.Zero(t, plan.Changes())
			assert.Empty(t, eng.applied)
		})
	}
}

// A list no type of the import gives a key stays in the preview, so the engine
// refuses it before anything is applied.
func TestPlanImport_KeepsAListTheImportGivesNoKey(t *testing.T) {
	eng := listCheckingEngine{newFakeEngine(typeOf("post"))}
	b := &Bundle{Schemas: []domain.Schema{
		typeOf("author", relationField("posts", "post", domain.RelHasMany)),
		typeOf("post", domain.SchemaField{Name: "body", FieldType: "text"}),
	}}
	_, err := ApplyBundle(context.Background(), eng, b)
	var invalid *InvalidSchemaError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, "author", invalid.Name)
	assert.Empty(t, eng.applied)
}

// strictListEngine refuses every definition with a has_many as invalid when it
// is asked for its stored form.
type strictListEngine struct{ listCheckingEngine }

func (e strictListEngine) NormalizeDefinition(_ context.Context, name string, def json.RawMessage) (json.RawMessage, error) {
	var s domain.Schema
	if err := json.Unmarshal(def, &s); err != nil {
		return nil, err
	}
	for _, f := range s.Fields {
		if f.RelationType == domain.RelHasMany {
			return nil, fmt.Errorf("%w: field %q of %q is invalid", core.ErrValidation, f.Name, name)
		}
	}
	return def, nil
}

// A list the preview leaves out is still validated before anything is applied.
func TestPlanImport_ValidatesAListThePreviewLeavesOut(t *testing.T) {
	eng := strictListEngine{listCheckingEngine{newFakeEngine(typeOf("post"))}}
	_, err := ApplyBundle(context.Background(), eng, &Bundle{Schemas: []domain.Schema{
		typeOf("author", relationField("posts", "post", domain.RelHasMany)),
		typeOf("post", relationField("author", "author", domain.RelBelongsTo)),
	}})
	var invalid *InvalidSchemaError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, "author", invalid.Name)
	assert.Empty(t, eng.applied)
}

// A list the target holds without a key, as one stored before that was
// refused, stays while the import gives it the key. An import that stops
// before then leaves it there.
func TestSteps_KeepsAStoredList(t *testing.T) {
	author := typeOf("author", relationField("posts", "post", domain.RelHasMany))
	eng := listCheckingEngine{newFakeEngine(author, typeOf("post"))}
	author.DisplayName = "Writers"
	post := typeOf("post", relationField("author", "author", domain.RelBelongsTo))
	b := &Bundle{Schemas: []domain.Schema{author, post}}
	plan, err := PlanImport(context.Background(), eng, b)
	require.NoError(t, err)
	assert.Equal(t, []Step{{Schema: author, Last: true}, {Schema: post, Last: true}}, plan.Steps(b))
}

// A list of a schema's own entries reads the definition that holds it, so it
// is never left out.
func TestSteps_KeepsAListOfASchemasOwnEntries(t *testing.T) {
	page := typeOf("page", relationField("parent", "page", domain.RelBelongsTo), relationField("children", "page", domain.RelHasMany))
	b := &Bundle{Schemas: []domain.Schema{page}}
	plan, err := PlanImport(context.Background(), listCheckingEngine{newFakeEngine(typeOf("page"))}, b)
	require.NoError(t, err)
	assert.Equal(t, []Step{{Schema: page, Last: true}}, plan.Steps(b))
}

// Two names of one table reached the engine, which stored the first type and
// refused the second, so the import stopped halfway. It is refused before
// anything is applied. A pair the target holds already is no reason to refuse.
func TestApplyBundle_RefusesTwoNewSchemasOfOneTable(t *testing.T) {
	for _, names := range [][2]string{{"Author", "author"}, {"blog-post", "blog_post"}} {
		pair := func() *Bundle { return &Bundle{Schemas: []domain.Schema{typeOf(names[0]), typeOf(names[1])}} }
		for held, stored := range map[string][]domain.Schema{"neither": nil, "one of them": {typeOf(names[0])}} {
			eng := newFakeEngine(stored...)
			_, err := ApplyBundle(context.Background(), eng, pair())
			var invalid *InvalidSchemaError
			require.ErrorAs(t, err, &invalid, "%s, with %s stored", names, held)
			assert.Equal(t, names[1], invalid.Name)
			assert.Contains(t, err.Error(), `share one table with content type "`+names[0]+`"`)
			assert.Empty(t, eng.applied)
		}

		plan, err := PlanImport(context.Background(), newFakeEngine(typeOf(names[0]), typeOf(names[1])), pair())
		require.NoError(t, err, "%s are both stored", names)
		assert.Zero(t, plan.Changes())
	}
}

// A list that no schema gives a key is refused before anything is applied,
// also when its target is one the import itself creates or changes first.
func TestPlanImport_RefusesAListItWouldStopAt(t *testing.T) {
	for name, tc := range map[string]struct {
		stored, bundle []domain.Schema
		refused        string
	}{
		"toward a type that drops the key it reads": {
			stored:  []domain.Schema{typeOf("post", domain.SchemaField{Name: "author_id", FieldType: "text"})},
			bundle:  []domain.Schema{typeOf("author", relationField("posts", "post", domain.RelHasMany)), typeOf("post", domain.SchemaField{Name: "body", FieldType: "text"})},
			refused: "post",
		},
		"toward a new type applied first": {
			bundle: []domain.Schema{
				typeOf("author", relationField("pinned", "post", domain.RelBelongsTo), relationField("posts", "post", domain.RelHasMany)),
				typeOf("post"),
			},
			refused: "author",
		},
		"toward a type that lists back": {
			stored: []domain.Schema{typeOf("post")},
			bundle: []domain.Schema{
				typeOf("author", relationField("posts", "post", domain.RelHasMany)),
				typeOf("post", relationField("author", "author", domain.RelBelongsTo), relationField("pinned_by", "author", domain.RelHasOne)),
			},
			refused: "post",
		},
	} {
		t.Run(name, func(t *testing.T) {
			eng := listCheckingEngine{newFakeEngine(tc.stored...)}
			_, err := ApplyBundle(context.Background(), eng, &Bundle{Schemas: tc.bundle})
			var invalid *InvalidSchemaError
			require.ErrorAs(t, err, &invalid)
			assert.Equal(t, tc.refused, invalid.Name)
			assert.Contains(t, err.Error(), "its entries")
			assert.Empty(t, eng.applied)
		})
	}
}

// A list toward a type that does not exist yet is stored, as a save stores it.
func TestApplyBundle_TakesAListAppliedBeforeItsTarget(t *testing.T) {
	eng := listCheckingEngine{newFakeEngine()}
	_, err := ApplyBundle(context.Background(), eng, &Bundle{Schemas: []domain.Schema{
		typeOf("author", relationField("posts", "post", domain.RelHasMany)), typeOf("post"),
	}})
	require.NoError(t, err)
	assert.Equal(t, []string{"author", "post"}, eng.applied)
}

// A save clears the system flags a bundle claims, so a key column an export
// flagged is a key again once its belongs_to is taken out by hand.
func TestApplyBundle_ReadsAKeyTheBundleFlagsAsSystem(t *testing.T) {
	_, err := ApplyBundle(context.Background(), newFakeEngine(), &Bundle{Schemas: []domain.Schema{
		typeOf("author", relationField("pinned", "post", domain.RelBelongsTo), relationField("posts", "post", domain.RelHasMany)),
		typeOf("post", domain.SchemaField{Name: "author_id", FieldType: "text", System: true}),
	}})
	require.NoError(t, err)
}
