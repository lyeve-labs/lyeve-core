package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

// A plugin without CapSchema gets an engine that refuses writes and reads
// through the one the host holds. No engine is held on a build without the
// plugin that supplies it, before that plugin starts and after it stops. The
// reads then answer ErrNoSchemaEngine, the way SchemaSource answers it. They
// used to forward to the missing engine and panic.
func TestScopedHostSchema_RefusesWhenNoEngineIsInstalled(t *testing.T) {
	ctx := context.Background()
	se := NewScopedHost(&stubHost{}, "reader", CapDBRead).Schema()
	if se == nil {
		t.Fatal("Schema() = nil, want the refusing engine a plugin without CapSchema gets")
	}

	if _, err := se.List(ctx); !errors.Is(err, ErrNoSchemaEngine) {
		t.Errorf("List = %v, want ErrNoSchemaEngine", err)
	}
	if _, err := se.Get(ctx, "posts"); !errors.Is(err, ErrNoSchemaEngine) {
		t.Errorf("Get = %v, want ErrNoSchemaEngine", err)
	}
	if _, err := se.PreviewDDL(ctx, "posts", nil); !errors.Is(err, ErrNoSchemaEngine) {
		t.Errorf("PreviewDDL = %v, want ErrNoSchemaEngine", err)
	}
	if _, err := se.ValidateContent(ctx, "posts", map[string]any{"title": "x"}); !errors.Is(err, ErrNoSchemaEngine) {
		t.Errorf("ValidateContent = %v, want ErrNoSchemaEngine", err)
	}
	// Several plugins read definitions through SchemaSourceOf, which wraps
	// whatever Schema() returned.
	if _, err := SchemaSourceOf(se).GetByName(ctx, "posts"); !errors.Is(err, ErrNoSchemaEngine) {
		t.Errorf("SchemaSourceOf(...).GetByName = %v, want ErrNoSchemaEngine", err)
	}

	if err := se.Apply(ctx, "posts", nil); !errors.Is(err, ErrCapDenied) {
		t.Errorf("Apply = %v, want ErrCapDenied", err)
	}
	if err := se.Delete(ctx, "posts"); !errors.Is(err, ErrCapDenied) {
		t.Errorf("Delete = %v, want ErrCapDenied", err)
	}
	if n, err := se.ApplyPending(ctx); !errors.Is(err, ErrCapDenied) || n != 0 {
		t.Errorf("ApplyPending = (%d, %v), want (0, ErrCapDenied)", n, err)
	}
}

// A plugin can keep the value from Start, and the engine belongs to another
// plugin, which can register after it and stop before it. The refusing engine
// therefore asks the host on every read: taken before an engine was
// registered, it reads through the engine once there is one, and answers
// ErrNoSchemaEngine again after the engine is withdrawn.
func TestScopedHostSchema_ReadsWhateverEngineTheHostHoldsNow(t *testing.T) {
	ctx := context.Background()
	inner := &schemaHost{}
	se := NewScopedHost(inner, "reader", CapDBRead).Schema()

	if _, err := se.List(ctx); !errors.Is(err, ErrNoSchemaEngine) {
		t.Fatalf("List before registration = %v, want ErrNoSchemaEngine", err)
	}
	inner.schema = &stubSchemaEngine{}
	list, err := se.List(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("List after registration = (%d items, %v), want the engine's one", len(list), err)
	}
	inner.schema = nil
	if _, err := se.List(ctx); !errors.Is(err, ErrNoSchemaEngine) {
		t.Fatalf("List after withdrawal = %v, want ErrNoSchemaEngine", err)
	}
}

// A plugin holding CapSchema gets the host's engine itself, so with none
// installed it gets nil, which every caller of Schema() tests for.
func TestScopedHostSchema_GrantedPluginGetsTheHostsEngine(t *testing.T) {
	if se := NewScopedHost(&stubHost{}, "owner", CapSchema).Schema(); se != nil {
		t.Fatalf("Schema() with CapSchema and no engine = %T, want nil", se)
	}
	engine := &stubSchemaEngine{}
	if se := NewScopedHost(&schemaHost{schema: engine}, "owner", CapSchema).Schema(); se != engine {
		t.Fatalf("Schema() with CapSchema = %T, want the host's engine", se)
	}
}

// creatingSchemaEngine is an engine that also creates without altering, and
// records each create that reaches it.
type creatingSchemaEngine struct {
	stubSchemaEngine
	created []string
}

func (e *creatingSchemaEngine) Create(_ context.Context, name string, _ json.RawMessage) error {
	e.created = append(e.created, name)
	return nil
}

// A plugin holding CapSchema reaches the engine's create-only apply through
// its scoped host, because it gets the engine itself. A plugin without
// CapSchema gets the refusing engine, which offers no create, so creating a
// type needs the capability Apply needs.
func TestScopedHostSchema_CreateFollowsCapSchema(t *testing.T) {
	engine := &creatingSchemaEngine{}
	inner := &schemaHost{schema: engine}

	c, ok := NewScopedHost(inner, "owner", CapSchema).Schema().(SchemaCreator)
	if !ok {
		t.Fatal("Schema() with CapSchema is not a SchemaCreator, want the engine's create passed through")
	}
	if err := c.Create(context.Background(), "products", json.RawMessage(`{"fields":[]}`)); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if len(engine.created) != 1 || engine.created[0] != "products" {
		t.Fatalf("engine created %v, want [products]", engine.created)
	}

	if se, ok := NewScopedHost(inner, "reader", CapDBRead).Schema().(SchemaCreator); ok {
		t.Fatalf("Schema() without CapSchema = %T, a SchemaCreator, want no create offered", se)
	}
}

// renamingSchemaEngine is an engine that also answers which types were renamed.
type renamingSchemaEngine struct {
	stubSchemaEngine
	renamed map[string][]RenamedType
}

func (e *renamingSchemaEngine) RenamedFrom(_ context.Context, origin string) ([]RenamedType, error) {
	return e.renamed[origin], nil
}

// Which types were renamed is a read, so a plugin asks the engine through its
// scoped host with or without CapSchema, and without it still cannot write.
// An engine that cannot say does not offer the question to either.
func TestScopedHostSchema_RenamesNeedNoCapSchema(t *testing.T) {
	ctx := context.Background()
	want := RenamedType{Name: "feedback", Table: "_feedback"}
	inner := &schemaHost{schema: &renamingSchemaEngine{renamed: map[string][]RenamedType{"comments": {want}}}}
	plain := &schemaHost{schema: &stubSchemaEngine{}}

	for name, granted := range map[string]Capability{"owner": CapSchema, "reader": CapDBRead} {
		r, ok := NewScopedHost(inner, name, granted).Schema().(SchemaRenames)
		if !ok {
			t.Fatalf("%s: Schema() is not a SchemaRenames, want the engine's answer passed through", name)
		}
		got, err := r.RenamedFrom(ctx, "comments")
		if err != nil || len(got) != 1 || got[0] != want {
			t.Fatalf("%s: RenamedFrom = (%v, %v), want [%v]", name, got, err, want)
		}
		if se, ok := NewScopedHost(plain, name, granted).Schema().(SchemaRenames); ok {
			t.Fatalf("%s: Schema() of an engine without the method = %T, a SchemaRenames, want it not offered", name, se)
		}
	}

	se := NewScopedHost(inner, "reader", CapDBRead).Schema()
	if err := se.Apply(ctx, "comments", nil); !errors.Is(err, ErrCapDenied) {
		t.Errorf("Apply without CapSchema = %v, want ErrCapDenied", err)
	}
	if err := se.Delete(ctx, "comments"); !errors.Is(err, ErrCapDenied) {
		t.Errorf("Delete without CapSchema = %v, want ErrCapDenied", err)
	}
	if _, err := se.ApplyPending(ctx); !errors.Is(err, ErrCapDenied) {
		t.Errorf("ApplyPending without CapSchema = %v, want ErrCapDenied", err)
	}
}

// A plugin can keep the value while the engine is withdrawn or replaced by one
// that cannot say. Either is an error, never an answer of no renames, because
// an erasure would take that for nothing left to erase.
func TestScopedHostSchema_RenamesFailOnceNoEngineAnswers(t *testing.T) {
	inner := &schemaHost{schema: &renamingSchemaEngine{}}
	r, ok := NewScopedHost(inner, "reader", CapDBRead).Schema().(SchemaRenames)
	if !ok {
		t.Fatal("Schema() is not a SchemaRenames, want the question offered")
	}

	inner.schema = nil
	if _, err := r.RenamedFrom(context.Background(), "comments"); !errors.Is(err, ErrNoSchemaEngine) {
		t.Errorf("RenamedFrom after withdrawal = %v, want ErrNoSchemaEngine", err)
	}
	inner.schema = &stubSchemaEngine{}
	if _, err := r.RenamedFrom(context.Background(), "comments"); !errors.Is(err, ErrNoSchemaEngine) {
		t.Errorf("RenamedFrom of an engine without the method = %v, want ErrNoSchemaEngine", err)
	}
}

// A create of a name the tenant holds answers ErrSchemaExists. It is a
// conflict, so a route that maps only the sentinels answers 409, and a
// caller tells it apart from another tenant storing the table another way,
// which is a conflict too.
func TestErrSchemaExists_IsAConflictOfItsOwn(t *testing.T) {
	if !errors.Is(ErrSchemaExists, ErrConflict) {
		t.Fatal("ErrSchemaExists is not an ErrConflict")
	}
	exists := fmt.Errorf("create products: %w", ErrSchemaExists)
	if !errors.Is(exists, ErrSchemaExists) || !errors.Is(exists, ErrConflict) {
		t.Fatalf("wrapped %v lost a sentinel", exists)
	}
	shared := fmt.Errorf("field %q cannot share table _products: %w", "price", ErrConflict)
	if errors.Is(shared, ErrSchemaExists) {
		t.Fatalf("%v reads as ErrSchemaExists, want only ErrConflict", shared)
	}
}
