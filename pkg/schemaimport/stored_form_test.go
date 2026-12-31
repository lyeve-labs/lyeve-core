package schemaimport

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/domain"
)

// normalizingEngine stores a definition the way the schema engine does: the
// route's name wins, a caller's system flags are dropped, an id field goes
// first, a foreign key column follows every belongs_to relation and the
// opted-in timestamps go last, each marked system. It answers that stored
// form for a definition it has not stored, which is what lets an import tell
// a definition written by hand from a change.
type normalizingEngine struct {
	*fakeEngine
}

func newNormalizingEngine() *normalizingEngine {
	return &normalizingEngine{fakeEngine: newFakeEngine()}
}

func (e *normalizingEngine) NormalizeDefinition(_ context.Context, name string, def json.RawMessage) (json.RawMessage, error) {
	var sc domain.Schema
	if err := json.Unmarshal(def, &sc); err != nil {
		return nil, err
	}
	sc.Name = name
	derived := map[string]bool{"id": true, "created_at": true, "updated_at": true}
	for _, f := range sc.Fields {
		if f.FieldType == "relation" && f.RelationType == domain.RelBelongsTo {
			derived[domain.FKColumn(f.Name, f.RelationFKName)] = true
		}
	}
	fields := []domain.SchemaField{{Name: "id", FieldType: "uid", Required: true, Unique: true, Indexed: true, System: true}}
	for _, f := range sc.Fields {
		if derived[f.Name] {
			continue
		}
		f.System = false
		fields = append(fields, f)
		if f.FieldType == "relation" && f.RelationType == domain.RelBelongsTo {
			fields = append(fields, domain.SchemaField{Name: domain.FKColumn(f.Name, f.RelationFKName),
				FieldType: "uid", Required: f.Required, Indexed: true, System: true})
		}
	}
	if sc.WithCreatedAt {
		fields = append(fields, domain.SchemaField{Name: "created_at", FieldType: "datetime", Required: true, System: true})
	}
	if sc.WithUpdatedAt {
		fields = append(fields, domain.SchemaField{Name: "updated_at", FieldType: "datetime", Required: true, System: true})
	}
	sc.Fields = fields
	return json.Marshal(sc)
}

func (e *normalizingEngine) Apply(ctx context.Context, name string, def json.RawMessage) error {
	stored, err := e.NormalizeDefinition(ctx, name, def)
	if err != nil {
		return err
	}
	return e.fakeEngine.Apply(ctx, name, stored)
}

// handWrittenBundle is a project as a reader writes it, with none of the
// fields the engine adds.
func handWrittenBundle() *Bundle {
	return &Bundle{Schemas: []domain.Schema{
		{Name: "authors", DisplayName: "Authors", Fields: []domain.SchemaField{
			{Name: "name", FieldType: "text", Required: true},
		}},
		{Name: "posts", DisplayName: "Posts", WithCreatedAt: true, WithUpdatedAt: true, Fields: []domain.SchemaField{
			{Name: "title", FieldType: "text", Required: true,
				Validation: []domain.ValidationRule{{Rule: "max", Params: map[string]any{"value": 200}}}},
			relationField("author", "authors", domain.RelBelongsTo),
		}},
	}}
}

func TestPlanImport_DefinitionInItsStoredFormIsUnchanged(t *testing.T) {
	ctx := context.Background()
	eng := newNormalizingEngine()
	_, err := ApplyBundle(ctx, eng, handWrittenBundle())
	require.NoError(t, err)

	plan, err := PlanImport(ctx, eng, handWrittenBundle())
	require.NoError(t, err)
	for _, s := range plan.Schemas {
		assert.Equal(t, ActionUnchanged, s.Action, "%s as written reads as a change", s.Name)
		assert.Empty(t, s.DDL, s.Name)
	}
	assert.Zero(t, plan.Changes())

	exported, err := ExportBundle(ctx, eng, "test")
	require.NoError(t, err)
	plan, err = PlanImport(ctx, eng, exported)
	require.NoError(t, err)
	assert.Zero(t, plan.Changes(), "the engine's own export reads as a change")

	eng.applied = nil
	_, err = ApplyBundle(ctx, eng, handWrittenBundle())
	require.NoError(t, err)
	assert.Empty(t, eng.applied, "an identical import wrote a content type")
}

func TestPlanImport_ChangeWithoutDDLIsUpdate(t *testing.T) {
	ctx := context.Background()
	eng := newNormalizingEngine()
	_, err := ApplyBundle(ctx, eng, handWrittenBundle())
	require.NoError(t, err)

	tests := map[string]func(*domain.Schema){
		"label":      func(s *domain.Schema) { s.DisplayName = "Articles" },
		"validation": func(s *domain.Schema) { s.Fields[0].Validation[0].Params["value"] = 120 },
		"flag":       func(s *domain.Schema) { s.WithSoftDelete = true },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			b := handWrittenBundle()
			change(&b.Schemas[1])
			plan, err := PlanImport(ctx, eng, b)
			require.NoError(t, err)
			actions := map[string]Action{}
			for _, s := range plan.Schemas {
				actions[s.Name] = s.Action
			}
			assert.Equal(t, ActionUnchanged, actions["authors"])
			assert.Equal(t, ActionUpdate, actions["posts"])
		})
	}
}

func TestApplyBundle_UnchangedCycleIsNotAppliedAgain(t *testing.T) {
	ctx := context.Background()
	cycle := func() *Bundle {
		return &Bundle{Schemas: []domain.Schema{
			{Name: "a", Fields: []domain.SchemaField{relationField("b", "b", domain.RelBelongsTo)}},
			{Name: "b", Fields: []domain.SchemaField{relationField("a", "a", domain.RelBelongsTo)}},
		}}
	}
	eng := newFakeEngine()
	_, err := ApplyBundle(ctx, eng, cycle())
	require.NoError(t, err)

	eng.applied = nil
	plan, err := ApplyBundle(ctx, eng, cycle())
	require.NoError(t, err)
	assert.Empty(t, plan.SecondPass, "every table exists")
	assert.Zero(t, plan.Changes())
	assert.Empty(t, eng.applied, "the second pass rewrote a content type the import left unchanged")
}
