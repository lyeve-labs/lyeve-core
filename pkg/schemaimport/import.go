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
	// A schema whose own table and every table it references exist is not named,
	// though Plan.Steps can still apply it again to add a list. Plan.FirstPass
	// answers what the first of the two applies stores.
	SecondPass []string `json:"second_pass,omitempty"`

	// stored is what the target held when the import was planned, by table.
	stored map[string]domain.Schema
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

// Step is one apply of an import.
type Step struct {
	// Schema is the definition to apply. It leaves out what a later step of the
	// same schema adds.
	Schema domain.Schema
	// Last reports that no later step applies this schema again.
	Last bool
}

// Steps returns the applies that take the target to b, in order. b is the
// bundle the plan was made from. A plan that PlanImport did not make does not
// know what the target holds, and holds back no list toward a stored schema.
//
// A schema of SecondPass is applied again once every table exists. So is one
// with a has_one or has_many that reads a key its target gains in this import,
// because an engine refuses a list with no key to read. Its first apply leaves
// the list out. Of schemas that list each other, some take one apply more,
// which stores their keys before any of them lists another.
func (p Plan) Steps(b *Bundle) []Step {
	byName := make(map[string]domain.Schema, len(b.Schemas))
	for _, s := range b.Schemas {
		byName[s.Name] = s
	}
	bundled := byTable(b.Schemas)
	current := make(map[string]domain.Schema, len(p.stored)+len(b.Schemas))
	maps.Copy(current, p.stored)

	var steps []Step
	apply := func(s domain.Schema, last bool) {
		steps = append(steps, Step{Schema: s, Last: last})
		current[domain.TableName(s.Name)] = asSaved(s)
	}
	var again []domain.Schema
	for _, item := range p.Schemas {
		s, ok := byName[item.Name]
		if !ok || item.Action == ActionUnchanged {
			continue
		}
		first, last := s, true
		if slices.Contains(p.SecondPass, s.Name) {
			first, last = p.FirstPass(s), false
		}
		first, waits := withoutWaitingLists(first, current, bundled)
		last = last && !waits
		apply(first, last)
		if !last {
			again = append(again, s)
		}
	}
	for {
		i := slices.IndexFunc(again, func(s domain.Schema) bool {
			_, waits := withoutWaitingLists(s, current, bundled)
			return !waits
		})
		if i < 0 {
			break
		}
		apply(again[i], true)
		again = slices.Delete(again, i, i+1)
	}
	// Each schema left lists another one left. Once each has its keys, every
	// list has one to read.
	var lists []domain.Schema
	for _, s := range again {
		keys, waits := withoutWaitingLists(s, current, bundled)
		apply(keys, !waits)
		if waits {
			lists = append(lists, s)
		}
	}
	for _, s := range lists {
		apply(s, true)
	}
	return steps
}

// byTable is the schemas of a bundle by table, each as a save reads it.
func byTable(schemas []domain.Schema) map[string]domain.Schema {
	out := make(map[string]domain.Schema, len(schemas))
	for _, s := range schemas {
		out[domain.TableName(s.Name)] = asSaved(s)
	}
	return out
}

// asSaved returns s without the system flags a bundle claims, which a save
// clears. A key column that lost its belongs_to is a field of its own then.
func asSaved(s domain.Schema) domain.Schema {
	s.Fields = slices.Clone(s.Fields)
	for i := range s.Fields {
		s.Fields[i].System = false
	}
	return s
}

// withoutWaitingLists returns s without each list that is unreadable in
// current and that the target's definition in bundled gives a key, and whether
// it left any out. One that no schema gives a key stays, so it is refused.
func withoutWaitingLists(s domain.Schema, current, bundled map[string]domain.Schema) (domain.Schema, bool) {
	out := withoutFields(s, func(f domain.SchemaField) bool {
		target, ok := bundled[domain.TableName(f.RelationTo)]
		if !ok || !unreadableList(s, f, current) {
			return false
		}
		_, gains := core.InverseKey(s.Name, f, &target)
		return gains
	})
	return out, len(out.Fields) < len(s.Fields)
}

// isList reports whether f keeps no column and reads its entries by a key of
// its target.
func isList(f domain.SchemaField) bool {
	return f.FieldType == "relation" && (f.RelationType == domain.RelHasOne || f.RelationType == domain.RelHasMany)
}

// unreadableList reports whether f is a has_one or has_many of s whose target
// in current has no key to read it by. That is what an engine refuses on an
// apply. It does not read a list current holds unchanged, nor one whose target
// does not exist yet. A list of a schema's own entries reads the definition
// being applied, which the preview has checked.
func unreadableList(s domain.Schema, f domain.SchemaField, current map[string]domain.Schema) bool {
	table, to := domain.TableName(s.Name), domain.TableName(f.RelationTo)
	if !isList(f) || to == table {
		return false
	}
	if slices.ContainsFunc(current[table].Fields, func(o domain.SchemaField) bool {
		return o.Name == f.Name && o.RelationType == f.RelationType &&
			domain.TableName(o.RelationTo) == to && o.RelationFKName == f.RelationFKName
	}) {
		return false
	}
	target, exists := current[to]
	if !exists {
		return false
	}
	_, ok := core.InverseKey(s.Name, f, &target)
	return !ok
}

// refuseUnreadableList answers the first step an engine would refuse on the way
// through steps, as an *InvalidSchemaError: one that adds a list with no key to
// read, or takes away the key a list reads. The preview of one schema cannot
// see it, because the other can be one the import creates earlier.
func (p Plan) refuseUnreadableList(steps []Step) error {
	current := maps.Clone(p.stored)
	for _, step := range steps {
		s := step.Schema
		for _, f := range s.Fields {
			if unreadableList(s, f, current) {
				return &InvalidSchemaError{Name: s.Name, Err: fmt.Errorf(
					"%w: the %s field %q cannot read its entries, because %q has no key toward %q for it. Give %q a belongs_to toward %q, or set relation_fk_name to the key column of one it has",
					core.ErrValidation, f.RelationType, f.Name, f.RelationTo, s.Name, f.RelationTo, s.Name)}
			}
		}
		table := domain.TableName(s.Name)
		prev, saved := current[table], asSaved(s)
		for _, other := range slices.Sorted(maps.Keys(current)) {
			o := current[other]
			for _, f := range o.Fields {
				if other == table || domain.TableName(f.RelationTo) != table || !isList(f) {
					continue
				}
				_, was := core.InverseKey(o.Name, f, &prev)
				if _, ok := core.InverseKey(o.Name, f, &saved); was && !ok {
					return &InvalidSchemaError{Name: s.Name, Err: fmt.Errorf(
						"%w: it takes away the key that the %s field %q of %q reads its entries by. Keep that key, or set relation_fk_name on %q to the key column of another belongs_to toward %q",
						core.ErrValidation, f.RelationType, f.Name, o.Name, f.Name, o.Name)}
				}
			}
		}
		current[table] = saved
	}
	return nil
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
	existing, err := existingSchemas(ctx, eng)
	if err != nil {
		return Plan{}, err
	}
	if err := b.refuseSharedTable(existing); err != nil {
		return Plan{}, err
	}
	b.nameTargets(existing)
	ordered, cyclic := b.Ordered()

	inBundle := make(map[string]struct{}, len(b.Schemas))
	for _, s := range b.Schemas {
		inBundle[s.Name] = struct{}{}
	}
	bundled := byTable(b.Schemas)

	plan := Plan{Schemas: make([]PlannedSchema, 0, len(ordered)), stored: make(map[string]domain.Schema, len(existing))}
	for name, s := range existing {
		plan.stored[domain.TableName(name)] = s
	}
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
			stmts, err := previewSchema(ctx, eng, s, definition, plan.stored, bundled)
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

	if len(plan.Blocked()) == 0 {
		if err := plan.refuseUnreadableList(plan.Steps(b)); err != nil {
			return Plan{}, err
		}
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

	applied := make(map[string]bool, len(plan.Schemas))
	for _, step := range plan.Steps(b) {
		name := step.Schema.Name
		definition, err := json.Marshal(step.Schema)
		if err != nil {
			return plan, fmt.Errorf("schema %q: %w", name, err)
		}
		if err := eng.Apply(ctx, name, definition); err != nil {
			err = fmt.Errorf("apply %q: %w", name, err)
			if applied[name] {
				err = fmt.Errorf("second pass: %w", err)
			}
			return plan, err
		}
		applied[name] = true
	}
	return plan, nil
}

// previewSchema previews s, whose encoded form is definition, without the lists
// that read a key the import has yet to store. An engine reads a list against
// the stored target, and would refuse one the import is about to give its key.
// A list has no column, so the statements are the same without it. The whole
// definition is still validated by an engine that is a Normalizer.
func previewSchema(ctx context.Context, eng Engine, s domain.Schema, definition json.RawMessage, stored, bundled map[string]domain.Schema) ([]core.DDLStatement, error) {
	keyed, waits := withoutWaitingLists(s, stored, bundled)
	if waits {
		if n, ok := eng.(Normalizer); ok {
			if _, err := n.NormalizeDefinition(ctx, s.Name, definition); err != nil {
				return nil, err
			}
		}
		var err error
		if definition, err = json.Marshal(keyed); err != nil {
			return nil, err
		}
	}
	return eng.PreviewDDL(ctx, s.Name, definition)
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

// refuseSharedTable answers two schemas of b that share a table, as names that
// differ only in case or in a dash for an underscore do. The engine refuses
// the second of them once the first is stored. A pair the target holds
// already, from before the engine refused one, still imports.
func (b *Bundle) refuseSharedTable(existing map[string]domain.Schema) error {
	byTable := make(map[string]string, len(b.Schemas))
	for _, s := range b.Schemas {
		table := domain.TableName(s.Name)
		other, taken := byTable[table]
		byTable[table] = s.Name
		if !taken || other == s.Name {
			continue
		}
		_, first := existing[other]
		_, second := existing[s.Name]
		if first && second {
			continue
		}
		return &InvalidSchemaError{Name: s.Name, Err: fmt.Errorf(
			"%w: it would share one table with content type %q, so rename one of them", core.ErrValidation, other)}
	}
	return nil
}

// nameTargets spells the target of every relation in b as the schema of that
// table does. A schema of the bundle comes before one that only existing
// holds, and a target that is a schema's own name stays.
func (b *Bundle) nameTargets(existing map[string]domain.Schema) {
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

// existingSchemas reads what the target holds, by name.
func existingSchemas(ctx context.Context, eng Engine) (map[string]domain.Schema, error) {
	raw, err := eng.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list existing schemas: %w", err)
	}
	out := make(map[string]domain.Schema, len(raw))
	for _, def := range raw {
		var s domain.Schema
		if err := json.Unmarshal(def, &s); err != nil {
			continue
		}
		if s.Name != "" {
			out[s.Name] = s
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
