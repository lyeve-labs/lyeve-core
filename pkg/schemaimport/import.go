package schemaimport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// Action is what importing one schema would do to the target.
type Action string

const (
	// ActionCreate means the target has no schema by this name.
	ActionCreate Action = "create"
	// ActionUpdate means a schema by this name exists and differs.
	ActionUpdate Action = "update"
	// ActionUnchanged means the target already holds this definition.
	ActionUnchanged Action = "unchanged"
)

// PlannedSchema is one schema's place in an import.
type PlannedSchema struct {
	Name   string `json:"name"`
	Action Action `json:"action"`

	// DDL is the statements the schema engine would run. Empty for an
	// unchanged schema.
	DDL []string `json:"ddl,omitempty"`

	// Dependencies names the schemas this one references. A name not in the
	// bundle must already exist in the target.
	Dependencies []string `json:"dependencies,omitempty"`

	// Missing names dependencies that are neither in the bundle nor in the
	// target, so applying this schema would fail.
	Missing []string `json:"missing,omitempty"`
}

// Plan is the full effect of an import, in the order it would be applied.
type Plan struct {
	Schemas []PlannedSchema `json:"schemas"`

	// SecondPass names schemas in a reference cycle with a table still to be
	// created, which are applied twice: once to create the table, and again once
	// every table exists to add the constraints the first pass had to leave out.
	// A schema whose own table and every table it references exist is applied
	// whole. Plan.FirstPass answers what the first of the two applies stores.
	SecondPass []string `json:"second_pass,omitempty"`
}

// FirstPass returns the definition a schema named in SecondPass is applied with
// the first time. A schema the plan creates leaves out every relation to
// another schema, as FirstPass does. One that is stored already leaves out only
// its relations to schemas the plan creates, so it keeps the ones it has when
// the import stops before the second pass.
func (p Plan) FirstPass(s domain.Schema) domain.Schema {
	created := make(map[string]bool, len(p.Schemas))
	for _, item := range p.Schemas {
		created[item.Name] = item.Action == ActionCreate
	}
	if created[s.Name] {
		return FirstPass(s)
	}
	return withoutRelations(s, func(target string) bool { return created[target] })
}

// Blocked reports the schemas whose dependencies cannot be satisfied. An import
// with any of these would fail part-way, leaving the target holding some of the
// bundle and not the rest.
func (p Plan) Blocked() []string {
	var out []string
	for _, s := range p.Schemas {
		if len(s.Missing) > 0 {
			out = append(out, s.Name)
		}
	}
	return out
}

// Changes reports how many schemas the import would create or alter.
func (p Plan) Changes() int {
	n := 0
	for _, s := range p.Schemas {
		if s.Action != ActionUnchanged {
			n++
		}
	}
	return n
}

// Engine is the part of core.SchemaEngine an import needs.
type Engine interface {
	Apply(ctx context.Context, name string, definition json.RawMessage) error
	PreviewDDL(ctx context.Context, name string, definition json.RawMessage) ([]core.DDLStatement, error)
	Get(ctx context.Context, name string) (json.RawMessage, error)
	List(ctx context.Context) ([]json.RawMessage, error)
}

// Normalizer is an Engine that answers a definition in the form it would
// store it, without storing it. An engine fills in what a definition leaves
// out, such as an id field, so a definition written by hand never reads back
// exactly as sent. An import compares the stored form with the stored
// definition when the engine offers one, and the definition as sent
// otherwise.
type Normalizer interface {
	NormalizeDefinition(ctx context.Context, name string, definition json.RawMessage) (json.RawMessage, error)
}

// BundleChecker is an Engine that can refuse what the schemas of an import
// make together, which a preview of each one alone cannot see. An import asks
// it once every schema it would create or change has passed its own preview,
// and before any is applied. It does not ask about an import with a missing
// dependency. definitions holds those schemas by name.
//
// It answers the name of the schema it refuses and a reason that wraps
// core.ErrValidation. Any other error fails the plan.
type BundleChecker interface {
	CheckBundle(ctx context.Context, definitions map[string]json.RawMessage) (refused string, err error)
}

// InvalidSchemaError is an import the schema engine refused because one of
// its definitions is invalid. Err is the engine's refusal, which names the
// field it could not accept.
type InvalidSchemaError struct {
	Name string
	Err  error
}

// Error names the schema and the engine's reason. An engine that wraps
// core.ErrValidation leads its message with that sentinel's text, which this
// error already conveys, so the prefix is left out.
func (e *InvalidSchemaError) Error() string {
	why := strings.TrimPrefix(e.Err.Error(), core.ErrValidation.Error()+": ")
	return fmt.Sprintf("content type %q: %s", e.Name, why)
}

func (e *InvalidSchemaError) Unwrap() error { return e.Err }

// SchemaName names the definition the engine refused, so a caller matching
// the error by behavior can report it against that definition.
func (e *InvalidSchemaError) SchemaName() string { return e.Name }

// PlanImport works out what importing a bundle would do without changing
// anything.
//
// Always run before Apply on anything that matters: an import is a sequence of
// DDL statements against a live database, and the point of a preview is to see
// the destructive ones before they run rather than after.
//
// Every schema the import would create or change is previewed through the
// engine, which validates it, and an engine that is a BundleChecker then reads
// them together. A schema the engine refuses as invalid fails the plan with an
// *InvalidSchemaError.
//
// It spells each relation's target in b as the schema of that table does, in
// the bundle or the target. A relation can name its target in another case,
// and the order, the check for a missing schema and the comparison with what
// is stored all go by the name.
func PlanImport(ctx context.Context, eng Engine, b *Bundle) (Plan, error) {
	if eng == nil {
		return Plan{}, errors.New("no schema engine")
	}
	existing, err := existingNames(ctx, eng)
	if err != nil {
		return Plan{}, err
	}
	b.nameTargets(existing)
	ordered, cyclic := b.Ordered()

	inBundle := make(map[string]struct{}, len(b.Schemas))
	for _, s := range b.Schemas {
		inBundle[s.Name] = struct{}{}
	}

	plan := Plan{Schemas: make([]PlannedSchema, 0, len(ordered))}
	for _, name := range cyclic {
		i := slices.IndexFunc(b.Schemas, func(s domain.Schema) bool { return s.Name == name })
		tables := append(Dependencies(b.Schemas[i]), name)
		if slices.ContainsFunc(tables, func(t string) bool { _, ok := existing[t]; return !ok }) {
			plan.SecondPass = append(plan.SecondPass, name)
		}
	}
	previewed := map[string]json.RawMessage{}
	for _, s := range ordered {
		item := PlannedSchema{Name: s.Name, Dependencies: Dependencies(s)}
		for _, dep := range item.Dependencies {
			if _, ok := inBundle[dep]; ok {
				continue
			}
			if _, ok := existing[dep]; ok {
				continue
			}
			item.Missing = append(item.Missing, dep)
		}

		definition, err := json.Marshal(s)
		if err != nil {
			return Plan{}, fmt.Errorf("schema %q: %w", s.Name, err)
		}

		item.Action = ActionCreate
		if _, ok := existing[s.Name]; ok {
			same, err := matchesStored(ctx, eng, s.Name, definition)
			if err != nil {
				return Plan{}, err
			}
			item.Action = ActionUpdate
			if same {
				item.Action = ActionUnchanged
			}
		}

		if item.Action != ActionUnchanged && len(item.Missing) == 0 {
			// A preview against a table whose dependency is absent would report
			// the missing reference rather than the statements, and Missing
			// already says that more usefully.
			// The preview is also where the engine validates the definition,
			// so a bundle holding an invalid schema is refused here, before
			// ApplyBundle has applied any of it.
			stmts, err := eng.PreviewDDL(ctx, s.Name, definition)
			if errors.Is(err, core.ErrValidation) {
				return Plan{}, &InvalidSchemaError{Name: s.Name, Err: err}
			}
			if err != nil {
				return Plan{}, fmt.Errorf("preview %q: %w", s.Name, err)
			}
			for _, st := range stmts {
				item.DDL = append(item.DDL, st.SQL)
			}
			previewed[s.Name] = definition
		}
		plan.Schemas = append(plan.Schemas, item)
	}

	// A blocked import applies nothing, and the schemas it is blocked on were
	// not previewed, so the engine would read the rest beside stale ones.
	if c, ok := eng.(BundleChecker); ok && len(previewed) > 0 && len(plan.Blocked()) == 0 {
		refused, err := c.CheckBundle(ctx, previewed)
		if errors.Is(err, core.ErrValidation) {
			return Plan{}, &InvalidSchemaError{Name: refused, Err: err}
		}
		if err != nil {
			return Plan{}, fmt.Errorf("check the import: %w", err)
		}
	}
	return plan, nil
}

// ApplyBundle imports a bundle, in dependency order.
//
// Refuses to start when any schema's dependencies are missing. Applying what it
// can and stopping at the first failure would leave the target holding part of
// a project, which is harder to recover from than an import that never began.
func ApplyBundle(ctx context.Context, eng Engine, b *Bundle) (Plan, error) {
	plan, err := PlanImport(ctx, eng, b)
	if err != nil {
		return Plan{}, err
	}
	if blocked := plan.Blocked(); len(blocked) > 0 {
		return plan, fmt.Errorf("import would fail: %v reference content types that are neither in the bundle nor in the target", blocked)
	}

	byName := make(map[string]domain.Schema, len(b.Schemas))
	for _, s := range b.Schemas {
		byName[s.Name] = s
	}
	cyclic := make(map[string]bool, len(plan.SecondPass))
	for _, name := range plan.SecondPass {
		cyclic[name] = true
	}

	apply := func(name string, full bool) error {
		s, ok := byName[name]
		if !ok {
			return nil
		}
		if !full {
			s = plan.FirstPass(s)
		}
		definition, err := json.Marshal(s)
		if err != nil {
			return fmt.Errorf("schema %q: %w", name, err)
		}
		if err := eng.Apply(ctx, name, definition); err != nil {
			return fmt.Errorf("apply %q: %w", name, err)
		}
		return nil
	}

	for _, item := range plan.Schemas {
		if item.Action == ActionUnchanged {
			continue
		}
		if err := apply(item.Name, !cyclic[item.Name]); err != nil {
			return plan, err
		}
	}

	// Schemas in a reference cycle could not carry their constraints on the
	// first pass, because the table on the other side did not exist yet. An
	// unchanged one was never applied without them, so it is left alone.
	unchanged := make(map[string]bool, len(plan.Schemas))
	for _, item := range plan.Schemas {
		unchanged[item.Name] = item.Action == ActionUnchanged
	}
	for _, name := range plan.SecondPass {
		if unchanged[name] {
			continue
		}
		if err := apply(name, true); err != nil {
			return plan, fmt.Errorf("second pass: %w", err)
		}
	}
	return plan, nil
}

// ExportBundle reads every schema in the target into a bundle.
func ExportBundle(ctx context.Context, eng Engine, source string) (*Bundle, error) {
	if eng == nil {
		return nil, errors.New("no schema engine")
	}
	raw, err := eng.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list schemas: %w", err)
	}
	b := &Bundle{Version: BundleVersion, Source: source}
	for _, def := range raw {
		var s domain.Schema
		if err := json.Unmarshal(def, &s); err != nil {
			return nil, fmt.Errorf("read stored schema: %w", err)
		}
		b.Schemas = append(b.Schemas, s)
	}
	// Exported in dependency order so the file can be replayed top to bottom by
	// anything that does not sort it again.
	ordered, _ := b.Ordered()
	b.Schemas = ordered
	return b, nil
}

// nameTargets spells the target of every relation in b as the schema of that
// table does. A schema of the bundle comes before one that only existing
// holds, and a target that is a schema's own name stays.
func (b *Bundle) nameTargets(existing map[string]struct{}) {
	exact, byTable := map[string]bool{}, map[string]string{}
	add := func(name string) {
		exact[name] = true
		if table := domain.TableName(name); byTable[table] == "" {
			byTable[table] = name
		}
	}
	for _, s := range b.Schemas {
		add(s.Name)
	}
	for _, name := range slices.Sorted(maps.Keys(existing)) {
		add(name)
	}
	for _, s := range b.Schemas {
		for i, f := range s.Fields {
			if f.FieldType != "relation" || f.RelationTo == "" || exact[f.RelationTo] {
				continue
			}
			if name := byTable[domain.TableName(f.RelationTo)]; name != "" {
				s.Fields[i].RelationTo = name
			}
		}
	}
}

func existingNames(ctx context.Context, eng Engine) (map[string]struct{}, error) {
	raw, err := eng.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list existing schemas: %w", err)
	}
	out := make(map[string]struct{}, len(raw))
	for _, def := range raw {
		var s struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(def, &s); err != nil {
			continue
		}
		if s.Name != "" {
			out[s.Name] = struct{}{}
		}
	}
	return out, nil
}

// matchesStored reports whether the target already holds this definition.
// Compared as normalized JSON rather than as text, so key order and whitespace
// do not make an identical schema look like a change, and in the engine's
// stored form when it offers one, so neither do the fields it adds.
func matchesStored(ctx context.Context, eng Engine, name string, definition json.RawMessage) (bool, error) {
	stored, err := eng.Get(ctx, name)
	if err != nil {
		// The name is listed but unreadable. Treat it as a change rather than
		// failing the plan: Apply will report the real problem.
		return false, nil
	}
	if n, ok := eng.(Normalizer); ok {
		normalized, err := n.NormalizeDefinition(ctx, name, definition)
		if err != nil {
			// A definition the engine cannot read is a change, and the
			// preview that follows says why.
			return false, nil
		}
		definition = normalized
	}
	var a, bb any
	if err := json.Unmarshal(stored, &a); err != nil {
		return false, nil
	}
	if err := json.Unmarshal(definition, &bb); err != nil {
		return false, nil
	}
	x, err := json.Marshal(a)
	if err != nil {
		return false, nil
	}
	y, err := json.Marshal(bb)
	if err != nil {
		return false, nil
	}
	return bytes.Equal(x, y), nil
}
