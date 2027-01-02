package schemaimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// fakeEngine stands in for the schema engine.
//
// What is under test here is the planning: which schemas an import would touch,
// in what order, and what it refuses to start. Whether the generated DDL is
// correct is the schema engine's own question, and the schema engine answers
// it against real databases.
//
// It refuses a definition whose relation points at a schema it does not hold,
// the way a database refuses a foreign key to a table that does not exist. An
// engine that accepted everything would let an import of two content types
// that reference each other pass here and fail on every real database.
type fakeEngine struct {
	stored  map[string]json.RawMessage
	applied []string
	defs    []domain.Schema
	failOn  string
	// invalid names a definition the engine refuses as invalid when it
	// previews it, the way a real engine validates there.
	invalid string
}

func newFakeEngine(existing ...domain.Schema) *fakeEngine {
	e := &fakeEngine{stored: map[string]json.RawMessage{}}
	for _, s := range existing {
		raw, _ := json.Marshal(s)
		e.stored[s.Name] = raw
	}
	return e
}

func (e *fakeEngine) Apply(_ context.Context, name string, def json.RawMessage) error {
	if name == e.failOn {
		return errors.New("apply refused")
	}
	var sc domain.Schema
	if err := json.Unmarshal(def, &sc); err != nil {
		return err
	}
	for _, dep := range Dependencies(sc) {
		if _, ok := e.stored[dep]; !ok {
			return errors.New("relation " + name + " -> " + dep + ": referenced table does not exist")
		}
	}
	e.applied = append(e.applied, name)
	e.defs = append(e.defs, sc)
	e.stored[name] = def
	return nil
}

func (e *fakeEngine) PreviewDDL(_ context.Context, name string, _ json.RawMessage) ([]core.DDLStatement, error) {
	if name == e.invalid {
		return nil, fmt.Errorf("%w: field \"title\": unknown field_type", core.ErrValidation)
	}
	return []core.DDLStatement{{SQL: "CREATE TABLE _" + name + " (...)"}}, nil
}

func (e *fakeEngine) Get(_ context.Context, name string) (json.RawMessage, error) {
	raw, ok := e.stored[name]
	if !ok {
		return nil, errors.New("not found")
	}
	return raw, nil
}

func (e *fakeEngine) List(context.Context) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(e.stored))
	for _, raw := range e.stored {
		out = append(out, raw)
	}
	return out, nil
}

func textSchema(name string) domain.Schema {
	return domain.Schema{
		Name:        name,
		DisplayName: displayName(name),
		Fields:      []domain.SchemaField{{Name: "title", FieldType: "text"}},
	}
}

func TestPlanImport_ClassifiesEachSchema(t *testing.T) {
	unchanged := textSchema("unchanged")
	changed := textSchema("changed")
	eng := newFakeEngine(unchanged, changed)

	modified := changed
	modified.Fields = append([]domain.SchemaField{}, changed.Fields...)
	modified.Fields = append(modified.Fields, domain.SchemaField{Name: "extra", FieldType: "number"})

	plan, err := PlanImport(context.Background(), eng, &Bundle{
		Schemas: []domain.Schema{unchanged, modified, textSchema("brand_new")},
	})
	require.NoError(t, err)

	actions := map[string]Action{}
	for _, s := range plan.Schemas {
		actions[s.Name] = s.Action
	}
	assert.Equal(t, ActionUnchanged, actions["unchanged"])
	assert.Equal(t, ActionUpdate, actions["changed"])
	assert.Equal(t, ActionCreate, actions["brand_new"])
	assert.Equal(t, 2, plan.Changes(), "an unchanged schema is not a change")
}

func TestPlanImport_UnchangedSchemaHasNoDDL(t *testing.T) {
	s := textSchema("article")
	plan, err := PlanImport(context.Background(), newFakeEngine(s), &Bundle{Schemas: []domain.Schema{s}})
	require.NoError(t, err)

	require.Len(t, plan.Schemas, 1)
	assert.Empty(t, plan.Schemas[0].DDL)
}

func TestPlanImport_ReportsMissingDependencies(t *testing.T) {
	// Applying this would fail part-way, leaving the target holding some of the
	// bundle and not the rest.
	plan, err := PlanImport(context.Background(), newFakeEngine(), &Bundle{
		Schemas: []domain.Schema{{
			Name:   "article",
			Fields: []domain.SchemaField{relationField("author", "person", domain.RelBelongsTo)},
		}},
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"article"}, plan.Blocked())
	assert.Equal(t, []string{"person"}, plan.Schemas[0].Missing)
}

func TestPlanImport_DependencyAlreadyInTargetIsNotMissing(t *testing.T) {
	// Importing one part of a project at a time has to work.
	plan, err := PlanImport(context.Background(), newFakeEngine(textSchema("person")), &Bundle{
		Schemas: []domain.Schema{{
			Name:   "article",
			Fields: []domain.SchemaField{relationField("author", "person", domain.RelBelongsTo)},
		}},
	})
	require.NoError(t, err)
	assert.Empty(t, plan.Blocked())
}

func TestApplyBundle_AppliesInDependencyOrder(t *testing.T) {
	eng := newFakeEngine()
	_, err := ApplyBundle(context.Background(), eng, &Bundle{Schemas: []domain.Schema{
		{Name: "article", Fields: []domain.SchemaField{relationField("author", "person", domain.RelBelongsTo)}},
		textSchema("person"),
	}})
	require.NoError(t, err)

	assert.Equal(t, []string{"person", "article"}, eng.applied,
		"the referenced table has to exist before the foreign key is added")
}

// A relation can spell its target in another case than the schema does. The
// import orders by the schema it means, whether the bundle or the target holds
// it, leaves it out of the first pass of a cycle like any other, and stores the
// schema's own name.
func TestApplyBundle_FindsATargetSpelledInAnotherCase(t *testing.T) {
	eng := newFakeEngine(textSchema("tag"))
	plan, err := ApplyBundle(context.Background(), eng, &Bundle{Schemas: []domain.Schema{
		{Name: "article", Fields: []domain.SchemaField{
			relationField("author", "Person", domain.RelBelongsTo),
			relationField("tag", "TAG", domain.RelBelongsTo),
		}},
		{Name: "person", Fields: []domain.SchemaField{relationField("latest", "Article", domain.RelBelongsTo)}},
	}})
	require.NoError(t, err)
	assert.Empty(t, plan.Blocked())
	assert.Equal(t, []string{"article", "person"}, plan.SecondPass)

	var stored domain.Schema
	require.NoError(t, json.Unmarshal(eng.stored["article"], &stored))
	require.Len(t, stored.Fields, 2)
	assert.Equal(t, "person", stored.Fields[0].RelationTo)
	assert.Equal(t, "tag", stored.Fields[1].RelationTo)
}

// A bundle written by hand keeps its spelling, and the target stores the
// schema's own. That is no change.
func TestPlanImport_AnotherCaseOfATargetIsNoChange(t *testing.T) {
	note := func(target string) domain.Schema {
		return domain.Schema{Name: "note", Fields: []domain.SchemaField{relationField("author", target, domain.RelBelongsTo)}}
	}
	eng := newFakeEngine(textSchema("person"), note("person"))
	plan, err := PlanImport(context.Background(), eng, &Bundle{Schemas: []domain.Schema{note("Person")}})
	require.NoError(t, err)
	require.Len(t, plan.Schemas, 1)
	assert.Equal(t, ActionUnchanged, plan.Schemas[0].Action)
}

// An older install can hold two schemas whose names differ only in case, and a
// relation that names one of them exactly means that one.
func TestPlanImport_KeepsATargetThatIsASchemasOwnName(t *testing.T) {
	b := &Bundle{Schemas: []domain.Schema{
		{Name: "article", Fields: []domain.SchemaField{relationField("author", "Person", domain.RelBelongsTo)}},
		textSchema("person"), textSchema("Person"),
	}}
	_, err := PlanImport(context.Background(), newFakeEngine(textSchema("person"), textSchema("Person")), b)
	require.NoError(t, err)
	assert.Equal(t, "Person", b.Schemas[0].Fields[0].RelationTo)
}

func TestApplyBundle_RefusesToStartWhenBlocked(t *testing.T) {
	eng := newFakeEngine()
	_, err := ApplyBundle(context.Background(), eng, &Bundle{Schemas: []domain.Schema{
		textSchema("standalone"),
		{Name: "article", Fields: []domain.SchemaField{relationField("author", "person", domain.RelBelongsTo)}},
	}})
	require.Error(t, err)

	assert.Empty(t, eng.applied,
		"nothing is applied, rather than leaving the target holding half a project")
}

func TestApplyBundle_SkipsUnchangedSchemas(t *testing.T) {
	existing := textSchema("article")
	eng := newFakeEngine(existing)

	_, err := ApplyBundle(context.Background(), eng, &Bundle{
		Schemas: []domain.Schema{existing, textSchema("fresh")},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"fresh"}, eng.applied)
}

func TestApplyBundle_AppliesCyclicSchemasTwice(t *testing.T) {
	// Neither table can carry its constraint on the first pass, so each is
	// applied again once both exist.
	eng := newFakeEngine()
	plan, err := ApplyBundle(context.Background(), eng, &Bundle{Schemas: []domain.Schema{
		{Name: "a", Fields: []domain.SchemaField{relationField("b", "b", domain.RelBelongsTo)}},
		{Name: "b", Fields: []domain.SchemaField{relationField("a", "a", domain.RelBelongsTo)}},
	}})
	require.NoError(t, err)

	require.NotEmpty(t, plan.SecondPass)
	assert.Greater(t, len(eng.applied), 2, "the cycle members are applied a second time")
	for i, def := range eng.defs {
		first := i < 2
		assert.Equal(t, first, len(def.Fields) == 0,
			"apply %d of %q: the first pass leaves the relation out and the second carries it", i, def.Name)
	}
	for _, name := range []string{"a", "b"} {
		var stored domain.Schema
		require.NoError(t, json.Unmarshal(eng.stored[name], &stored))
		assert.Len(t, stored.Fields, 1, "%q ends with its relation", name)
	}
	for _, name := range plan.SecondPass {
		count := 0
		for _, applied := range eng.applied {
			if applied == name {
				count++
			}
		}
		assert.Equal(t, 2, count, "schema %q applied twice", name)
	}
}

func TestApplyBundle_SecondPassCarriesAnIndexOverARelation(t *testing.T) {
	// The first pass leaves the index out with the relation it names, and the
	// second pass adds both.
	index := domain.SchemaIndex{Fields: []string{"author", "handle"}, Unique: true}
	eng := newFakeEngine()
	_, err := ApplyBundle(context.Background(), eng, &Bundle{Schemas: []domain.Schema{
		{
			Name: "post",
			Fields: []domain.SchemaField{
				{Name: "handle", FieldType: "slug"},
				relationField("author", "person", domain.RelBelongsTo),
			},
			Indexes: []domain.SchemaIndex{index},
		},
		{Name: "person", Fields: []domain.SchemaField{relationField("pinned", "post", domain.RelBelongsTo)}},
	}})
	require.NoError(t, err)

	var first, last *domain.Schema
	for i := range eng.defs {
		if eng.defs[i].Name != "post" {
			continue
		}
		if first == nil {
			first = &eng.defs[i]
		}
		last = &eng.defs[i]
	}
	require.NotNil(t, first)
	require.NotSame(t, first, last, "post is applied twice")
	assert.Empty(t, first.Indexes, "the first pass names no field it left out")
	assert.Equal(t, []domain.SchemaIndex{index}, last.Indexes)
}

// Every table of a stored cycle exists, so a change to its types is applied
// whole. Applied without its relations first, a type would be left without them
// when a later one fails, and the import run again would read them as new.
func TestApplyBundle_AppliesAStoredCycleWhole(t *testing.T) {
	cycle := func(extra ...domain.Schema) *Bundle {
		return &Bundle{Schemas: append([]domain.Schema{
			{Name: "a", Fields: []domain.SchemaField{relationField("b", "b", domain.RelBelongsTo)}},
			{Name: "b", Fields: []domain.SchemaField{relationField("a", "a", domain.RelBelongsTo)}},
		}, extra...)}
	}
	eng := newFakeEngine()
	_, err := ApplyBundle(context.Background(), eng, cycle())
	require.NoError(t, err)

	eng.applied, eng.defs = nil, nil
	b := cycle()
	b.Schemas[0].DisplayName, b.Schemas[1].DisplayName = "Another A", "Another B"
	eng.failOn = "a"
	plan, err := ApplyBundle(context.Background(), eng, b)
	require.Error(t, err)
	assert.Empty(t, plan.SecondPass)
	require.Equal(t, []string{"b"}, eng.applied)
	assert.Len(t, eng.defs[0].Fields, 1, "the import stopped with a type left without its relation")

	// A type that joins the cycle has no table yet, so it and the one that
	// references it take two passes. The stored one leaves out the relation to
	// the new type alone, so it keeps the one it has if the import stops there.
	eng.failOn = ""
	eng.applied, eng.defs = nil, nil
	b = cycle(domain.Schema{Name: "c", Fields: []domain.SchemaField{relationField("a", "a", domain.RelBelongsTo)}})
	b.Schemas[0].Fields = append(b.Schemas[0].Fields, relationField("c", "c", domain.RelBelongsTo))
	plan, err = ApplyBundle(context.Background(), eng, b)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a", "c"}, plan.SecondPass)
	at := slices.Index(eng.applied, "a")
	require.GreaterOrEqual(t, at, 0)
	assert.Equal(t, []domain.SchemaField{relationField("b", "b", domain.RelBelongsTo)}, eng.defs[at].Fields)
	var stored domain.Schema
	require.NoError(t, json.Unmarshal(eng.stored["a"], &stored))
	assert.Len(t, stored.Fields, 2, "the second pass adds the relation to the new type")
}

func TestApplyBundle_ReportsTheSchemaThatFailed(t *testing.T) {
	eng := newFakeEngine()
	eng.failOn = "article"

	_, err := ApplyBundle(context.Background(), eng, &Bundle{
		Schemas: []domain.Schema{textSchema("article")},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "article")
}

func TestPlanImport_RejectsANilEngine(t *testing.T) {
	_, err := PlanImport(context.Background(), nil, &Bundle{Schemas: []domain.Schema{textSchema("a")}})
	require.Error(t, err)
}

func TestExportBundle_RoundTripsThroughImport(t *testing.T) {
	source := newFakeEngine(
		domain.Schema{Name: "article", DisplayName: "Article", Fields: []domain.SchemaField{
			{Name: "title", FieldType: "text", Required: true},
			relationField("author", "person", domain.RelBelongsTo),
		}},
		textSchema("person"),
	)

	bundle, err := ExportBundle(context.Background(), source, "test")
	require.NoError(t, err)
	require.Len(t, bundle.Schemas, 2)
	assert.Equal(t, "person", bundle.Schemas[0].Name, "exported in dependency order")

	// The exported file has to be readable by the importer, or an export is
	// just a backup nobody can restore.
	rendered, err := bundle.MarshalYAML()
	require.NoError(t, err)
	parsed, err := ParseBundle(rendered)
	require.NoError(t, err)

	target := newFakeEngine()
	_, err = ApplyBundle(context.Background(), target, parsed)
	require.NoError(t, err)
	assert.Equal(t, []string{"person", "article"}, target.applied)
}

func TestExportBundle_RejectsANilEngine(t *testing.T) {
	_, err := ExportBundle(context.Background(), nil, "test")
	require.Error(t, err)
}

// An invalid definition is refused before anything is applied, so the target
// never holds the part of a bundle that sorted ahead of it.
func TestApplyBundle_AppliesNothingWhenTheEngineRefusesADefinition(t *testing.T) {
	eng := newFakeEngine()
	eng.invalid = "article"
	_, err := ApplyBundle(context.Background(), eng, &Bundle{Schemas: []domain.Schema{
		{Name: "article", Fields: []domain.SchemaField{relationField("author", "person", domain.RelBelongsTo)}},
		textSchema("person"),
	}})

	var invalid *InvalidSchemaError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, "article", invalid.Name)
	var named interface{ SchemaName() string }
	require.ErrorAs(t, err, &named)
	assert.Equal(t, "article", named.SchemaName())
	assert.ErrorIs(t, err, core.ErrValidation)
	assert.Equal(t, `content type "article": field "title": unknown field_type`, err.Error())
	assert.Empty(t, eng.applied)
}

// A preview that fails for any other reason is not a refused definition.
func TestPlanImport_OtherPreviewFailureIsNotAnInvalidSchema(t *testing.T) {
	_, err := PlanImport(context.Background(), previewFails{newFakeEngine()}, &Bundle{Schemas: []domain.Schema{textSchema("article")}})
	require.Error(t, err)
	var invalid *InvalidSchemaError
	assert.False(t, errors.As(err, &invalid))
}

type previewFails struct{ *fakeEngine }

func (previewFails) PreviewDDL(context.Context, string, json.RawMessage) ([]core.DDLStatement, error) {
	return nil, errors.New("database unavailable")
}

// checkingEngine refuses a bundle for what its schemas make together.
type checkingEngine struct {
	*fakeEngine
	asked  []map[string]json.RawMessage
	refuse string
	err    error
}

func (e *checkingEngine) CheckBundle(_ context.Context, definitions map[string]json.RawMessage) (string, error) {
	e.asked = append(e.asked, definitions)
	return e.refuse, e.err
}

// An engine that reads the schemas of an import together is asked once about
// all of them, with the ones the import leaves alone left out. A blocked
// import is not asked about, because it applies nothing.
func TestPlanImport_AsksTheEngineAboutTheBundleAsAWhole(t *testing.T) {
	changed := textSchema("changed")
	changed.DisplayName = "Another name"
	eng := &checkingEngine{fakeEngine: newFakeEngine(textSchema("same"), textSchema("changed"))}
	_, err := PlanImport(context.Background(), eng, &Bundle{Schemas: []domain.Schema{
		textSchema("same"), changed, textSchema("new"),
	}})
	require.NoError(t, err)
	require.Len(t, eng.asked, 1)
	assert.ElementsMatch(t, []string{"changed", "new"}, slices.Collect(maps.Keys(eng.asked[0])))
	assert.Contains(t, string(eng.asked[0]["changed"]), "Another name", "the engine read the stored definition")

	eng.asked = nil
	_, err = PlanImport(context.Background(), eng, &Bundle{Schemas: []domain.Schema{textSchema("same")}})
	require.NoError(t, err)
	assert.Empty(t, eng.asked, "an import that changes nothing has nothing to check")

	eng.refuse, eng.err = "changed", fmt.Errorf("%w: refused", core.ErrValidation)
	plan, err := PlanImport(context.Background(), eng, &Bundle{Schemas: []domain.Schema{
		changed, {Name: "dangling", Fields: []domain.SchemaField{relationField("author", "nobody", domain.RelBelongsTo)}},
	}})
	require.NoError(t, err)
	assert.Equal(t, []string{"dangling"}, plan.Blocked())
	assert.Empty(t, eng.asked, "a blocked import was checked beside a stale definition")
}

func TestApplyBundle_AppliesNothingWhenTheEngineRefusesTheBundle(t *testing.T) {
	bundle := &Bundle{Schemas: []domain.Schema{textSchema("a"), textSchema("b")}}
	eng := &checkingEngine{fakeEngine: newFakeEngine(), refuse: "b",
		err: fmt.Errorf("%w: a and b require each other", core.ErrValidation)}
	_, err := ApplyBundle(context.Background(), eng, bundle)
	var invalid *InvalidSchemaError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, "b", invalid.Name)
	assert.Equal(t, `content type "b": a and b require each other`, err.Error())
	assert.Empty(t, eng.applied)

	// A check that could not be made is not a refusal, and applies nothing.
	eng.err = errors.New("database unavailable")
	_, err = ApplyBundle(context.Background(), eng, bundle)
	require.ErrorIs(t, err, eng.err)
	assert.False(t, errors.As(err, &invalid))
	assert.Empty(t, eng.applied)
}
