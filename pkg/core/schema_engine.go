package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// SchemaEngine provides DDL lifecycle operations for content schemas.
// Plugins use this to manage the dynamic schema system.
type SchemaEngine interface {
	// Apply stores the schema definition and applies the corresponding DDL.
	// The definition is a JSON-encoded schema object. If a schema with the
	// given name already exists, it computes a diff and applies ALTER DDL.
	Apply(ctx context.Context, name string, definition json.RawMessage) error

	// Delete removes a schema definition and drops its content table.
	Delete(ctx context.Context, name string) error

	// PreviewDDL returns the DDL statements that would be executed for the
	// given schema definition without actually applying them.
	PreviewDDL(ctx context.Context, name string, definition json.RawMessage) ([]DDLStatement, error)

	// ApplyPending runs every statement the engine recorded and has not yet
	// applied.
	// Returns the number of statements applied.
	ApplyPending(ctx context.Context) (int, error)

	// List returns all registered schema definitions as JSON.
	List(ctx context.Context) ([]json.RawMessage, error)

	// Get returns a single schema definition by name.
	Get(ctx context.Context, name string) (json.RawMessage, error)

	// ValidateContent validates content data against a schema's validation rules.
	// Returns nil when all rules pass, or a slice of validation errors keyed by
	// i18n error codes for the caller to localize.
	//
	// It checks a whole entry by schema name and fills no defaults. The
	// kernel's own content writes go through ContentRules instead, and an
	// engine that supplies both answers them from one set of rules.
	ValidateContent(ctx context.Context, schemaName string, data map[string]any) ([]SchemaValidationError, error)
}

// SchemaCreator is a SchemaEngine that can create a content type without
// ever altering one. A caller finds it by asserting it on the engine Schema
// returns, which with CapSchema is the registered engine itself.
//
// Apply is an upsert, so a caller that reads the definitions, finds a name
// absent and then applies it alters a type someone created in between. Create
// decides that the name is absent under the same lock its DDL takes.
type SchemaCreator interface {
	// Create stores the definition and applies its DDL as Apply does, but
	// only when the tenant on ctx holds no schema of that name. A name it
	// already holds is an error wrapping ErrSchemaExists, and nothing is
	// changed. A name that differs from one the tenant holds only in case
	// is ErrSchemaExists too, so no caller reads the error's text. Any other
	// refusal is the one Apply would answer.
	Create(ctx context.Context, name string, definition json.RawMessage) error
}

// ErrSchemaExists is what SchemaCreator.Create answers for a name the tenant
// already holds. It wraps ErrConflict, so it maps to 409, and it is a
// sentinel of its own because another tenant storing the table another way
// is a conflict too, and a caller acts on the two differently.
var ErrSchemaExists = fmt.Errorf("the tenant already holds a content type of that name: %w", ErrConflict)

// SchemaRenames is implemented by a schema engine that can say which of the
// calling tenant's types were once named origin. A caller finds it by
// asserting it on the engine Schema returns. It is a read, so a plugin
// without CapSchema finds it too.
//
// Code that knows a type by a fixed name, such as an erasure that reads the
// comments a person left, misses its rows once the tenant renames the type.
// Only the engine that ran the rename knows where they went.
type SchemaRenames interface {
	// RenamedFrom lists the types of the tenant on ctx that were named origin
	// before and have another name or table now, and those the tenant deleted
	// under another name. A type that is still there is listed a second time,
	// with no table, when all that is kept under its name is its own (see
	// RenamedType). A type renamed back to origin is not listed, unless it
	// brought along what is kept from another type. Origin is then listed with
	// its own table, also once the type is deleted. The tenant can have given a
	// deleted name to another type since, so a caller looks the name up before
	// it takes a live entry there for the deleted type's. A ctx with no tenant
	// is an error, never every tenant.
	RenamedFrom(ctx context.Context, origin string) ([]RenamedType, error)
}

// RenamedType is one type SchemaRenames answers. A caller reads rows from
// Table and never derives it from Name, because a rename that stopped partway
// leaves the old name on a table that has already moved. An empty Table stands
// for the copies a plugin keeps under Name from a type that was named origin and
// is deleted. A name that one answer lists with its table alone can hold copies
// kept from another deleted type, so nothing tells whose a kept copy there is.
type RenamedType struct {
	Name  string // the type's name now, or the name it was deleted under
	Table string // its table now, or empty for the copies kept from deleted types
}

// SchemaValidationError is a single schema validation failure returned by
// SchemaEngine.ValidateContent.
type SchemaValidationError struct {
	Field   string         `json:"field"`
	Code    string         `json:"code"`
	Rule    string         `json:"rule"`
	Value   any            `json:"value,omitempty"`
	Message string         `json:"message"` // shown as written unless the kernel localizes the code
	Params  map[string]any `json:"-"`
}

// DDLStatement represents a single generated DDL step.
type DDLStatement struct {
	Description string `json:"description"`
	SQL         string `json:"sql"`
	DownSQL     string `json:"down_sql,omitempty"`
}

// SchemaSource reads content schema definitions. It is the engine's own way in
// to the schema registry, so the kernel's content path depends on this
// interface rather than on whatever stores the definitions.
//
// SchemaEngine is the other direction: a plugin calling the engine to apply
// DDL. This one is the engine calling out to whatever holds the definitions.
type SchemaSource interface {
	// GetByName returns one schema definition for the request's tenant.
	GetByName(ctx context.Context, name string) (*Schema, error)

	// List returns every schema definition for the request's tenant.
	List(ctx context.Context) ([]*Schema, error)
}

// SchemaEngineRegistrar is implemented by the engine host. The plugin that
// owns schema definitions calls it when it starts with its engine, and again
// with nil when it stops, so the registration follows the plugin's lifecycle
// rather than the process.
//
// This is the seam that makes the schema engine suppliable. Any package that
// can import this one can implement SchemaEngine and register it, so an
// install is not tied to one implementation.
//
// Through ScopedHost a registration needs CapSchema, and only the plugin that
// registered the engine may replace or clear it. A refusal comes back as the
// error, which the plugin's Start should return or log.
type SchemaEngineRegistrar interface {
	RegisterSchemaEngine(e SchemaEngine) error
}

// ErrNoSchemaEngine is what every schema read answers when no schema engine is
// installed. It is deliberately not a not-found: a caller has to be able to
// tell "this install cannot describe content types" from "that content type
// does not exist", because the two call for opposite actions.
var ErrNoSchemaEngine = errors.New("no schema engine is installed")

// AbsentSchemaSource is the registry an install has when no schema engine is
// installed. Every read fails with ErrNoSchemaEngine.
//
// It exists so the absence is loud. The obvious alternative, a source that
// reports no schemas, makes the content API answer an empty list for every
// name, and an empty list is what a caller sees after its data is deleted.
// Reporting emptiness for a missing engine would publish that reading on
// every route at once.
type AbsentSchemaSource struct{}

func (AbsentSchemaSource) GetByName(context.Context, string) (*Schema, error) {
	return nil, ErrNoSchemaEngine
}

func (AbsentSchemaSource) List(context.Context) ([]*Schema, error) {
	return nil, ErrNoSchemaEngine
}

// ErrSchemaNotFound is what a SchemaSource answers for a name it does not
// hold. It is public because the engine is a plugin: without a sentinel the
// kernel can read, a supplied engine reporting an unknown content type is
// indistinguishable from one reporting an outage, and the content API answers
// 503 where it should answer 404.
var ErrSchemaNotFound = errors.New("schema not found")

// SchemaSourceProvider is implemented by the engine host and forwarded by
// ScopedHost, and optionally by a SchemaEngine itself.
//
// On the host it answers the registry the content path reads, which is the
// plugin's once one has registered an engine and AbsentSchemaSource until
// then. The content path reads it per request and never at Start, because a
// plugin registers after the reader was built.
//
// On a SchemaEngine it is how an engine offers its definitions directly. Get
// and List answer JSON, so without this the content path decodes a document on
// every read. An engine holding definitions in memory implements this and
// hands back the values it already has. The two methods cannot live on one
// interface because SchemaEngine.List and SchemaSource.List share a name and
// differ in what they return.
type SchemaSourceProvider interface {
	SchemaSource() SchemaSource
}

// LazySchemaSource defers resolution to each call, so a reader built before a
// plugin starts still reads whatever that plugin registered.
//
// The content store is built while the host is, which is several boot steps
// before the first plugin Start. Given a source directly it would hold the
// absent registry of that moment for the life of the process, and a
// registered engine would serve the authoring routes while the content routes
// answered that no engine exists. A resolve that answers nil is treated as no
// engine at all.
func LazySchemaSource(resolve func() SchemaSource) SchemaSource {
	return lazySchemaSource{resolve: resolve}
}

type lazySchemaSource struct {
	resolve func() SchemaSource
}

func (l lazySchemaSource) now() SchemaSource {
	if l.resolve == nil {
		return AbsentSchemaSource{}
	}
	if s := l.resolve(); s != nil {
		return s
	}
	return AbsentSchemaSource{}
}

func (l lazySchemaSource) GetByName(ctx context.Context, name string) (*Schema, error) {
	return l.now().GetByName(ctx, name)
}

func (l lazySchemaSource) List(ctx context.Context) ([]*Schema, error) {
	return l.now().List(ctx)
}

// NoSchemaEngine reports whether src resolves to no engine at all.
//
// Absence is expressed by the source itself rather than by a flag beside it,
// and LazySchemaSource defers that answer, so a caller cannot learn it with a
// type assertion. Asking here resolves first, which is also what makes the
// answer follow a plugin that registers or stops after the caller was built.
func NoSchemaEngine(src SchemaSource) bool {
	switch s := src.(type) {
	case nil:
		return true
	case lazySchemaSource:
		return NoSchemaEngine(s.now())
	case AbsentSchemaSource:
		return true
	default:
		return false
	}
}

// ContentRules is what a content write has to satisfy before it is stored:
// the defaults a create fills in and the validation every write passes. The
// schema engine supplies them, because a definition's rules mean what that
// engine says they mean. The kernel applies them on every content write and
// stores nothing they have not passed.
//
// The kernel renders a failure in the caller's locale when its code is one
// the kernel's catalog holds, from the code and the parameters its message
// names, and the engine's Message is then ignored. The content codes it holds
// are VALIDATION_REQUIRED, VALIDATION_MIN_LENGTH, VALIDATION_MAX_LENGTH,
// VALIDATION_MIN_VALUE, VALIDATION_MAX_VALUE, VALIDATION_EMAIL,
// VALIDATION_UUID, VALIDATION_URL, VALIDATION_UNKNOWN_FIELD,
// VALIDATION_FIELD_TYPE, VALIDATION_RELATION_TARGET, and SCHEMA_VALIDATION_
// followed by EMAIL, URL, REGEX, ENUM, MIN, MAX, REQUIRED_WITH, REQUIRED_IF,
// LT_FIELD, GT_FIELD, LTE_FIELD, GTE_FIELD, RANGE, CUSTOM, CROSS_FIELD,
// PRECISION, READ_ONLY or SLUG. A failure with
// any other code keeps the Message the engine wrote, so an engine with codes
// of its own writes the sentence itself.
//
// ContentRules is what the kernel's content writes use. A plugin that checks
// a whole entry before writing it calls SchemaEngine.ValidateContent, which
// applies the same rules without filling defaults.
type ContentRules interface {
	// PrepareCreate fills every field data leaves out from its declared
	// default and validates the result, in that order, so a required field
	// with a default is satisfied by leaving it out. A field data carries is
	// kept as sent, an explicit null included. It returns the data to write
	// and the failures. An error means the rules could not be applied, and
	// the write is refused.
	PrepareCreate(ctx context.Context, sc *Schema, data map[string]any) (map[string]any, []SchemaValidationError, error)

	// ValidatePatch validates a partial update. A field patch leaves out is
	// not checked, and a field it carries gets every rule a create applies.
	// A cross-field rule reads current with patch laid over it, and runs only
	// when patch names one of its targets. No defaults are filled, because a
	// field an update leaves out keeps what is stored.
	ValidatePatch(ctx context.Context, sc *Schema, patch, current map[string]any) ([]SchemaValidationError, error)
}

// ContentRulesChecker is implemented by rules that can judge a write without
// recording a refusal. Rules may count each write they refuse, and a caller
// that only asks whether a body would pass writes nothing, so its question is
// not a refused write. It is optional and separate from ContentRules: a
// caller asserts it on the rules it holds, and asks PrepareCreate or
// ValidatePatch when the rules do not implement it.
type ContentRulesChecker interface {
	// CheckCreate answers what PrepareCreate answers for the same
	// arguments: the data with its defaults filled, and the failures. It
	// records nothing, so a refusal it finds is not counted.
	CheckCreate(ctx context.Context, sc *Schema, data map[string]any) (map[string]any, []SchemaValidationError, error)

	// CheckPatch answers what ValidatePatch answers for the same arguments.
	// It records nothing, so a refusal it finds is not counted.
	CheckPatch(ctx context.Context, sc *Schema, patch, current map[string]any) ([]SchemaValidationError, error)
}

// ContentRulesProvider is implemented by the engine host and forwarded by
// ScopedHost. It answers the rules of whatever schema engine is registered,
// and AbsentContentRules when none is or the registered one supplies none.
// A caller reads it per write and never at Start, as it reads SchemaSource.
type ContentRulesProvider interface {
	ContentRules() ContentRules
}

// ErrNoContentRules is what a content write answers when nothing can say
// whether it is valid. It wraps ErrNoSchemaEngine, because to a writer the
// two are one condition: the write is refused rather than stored unchecked.
var ErrNoContentRules = fmt.Errorf("%w, or it supplies no content rules", ErrNoSchemaEngine)

// AbsentContentRules refuses every write with ErrNoContentRules. It is what
// an install has with no schema engine, or with one that supplies no rules.
type AbsentContentRules struct{}

func (AbsentContentRules) PrepareCreate(context.Context, *Schema, map[string]any) (map[string]any, []SchemaValidationError, error) {
	return nil, nil, ErrNoContentRules
}

func (AbsentContentRules) ValidatePatch(context.Context, *Schema, map[string]any, map[string]any) ([]SchemaValidationError, error) {
	return nil, ErrNoContentRules
}

// ContentRulesOf answers the rules a SchemaEngine supplies, and
// AbsentContentRules for a nil engine or one that does not implement
// ContentRules.
func ContentRulesOf(e SchemaEngine) ContentRules {
	if r, ok := e.(ContentRules); ok {
		return r
	}
	return AbsentContentRules{}
}

// LazyContentRules defers resolution to each call, for the same reason
// LazySchemaSource does: the content path is built before any plugin starts
// and registers its engine. A resolve that answers nil refuses the write.
func LazyContentRules(resolve func() ContentRules) ContentRules {
	return lazyContentRules{resolve: resolve}
}

type lazyContentRules struct {
	resolve func() ContentRules
}

func (l lazyContentRules) now() ContentRules {
	if l.resolve == nil {
		return AbsentContentRules{}
	}
	if r := l.resolve(); r != nil {
		return r
	}
	return AbsentContentRules{}
}

func (l lazyContentRules) PrepareCreate(ctx context.Context, sc *Schema, data map[string]any) (map[string]any, []SchemaValidationError, error) {
	return l.now().PrepareCreate(ctx, sc, data)
}

func (l lazyContentRules) ValidatePatch(ctx context.Context, sc *Schema, patch, current map[string]any) ([]SchemaValidationError, error) {
	return l.now().ValidatePatch(ctx, sc, patch, current)
}

// CheckCreate forwards to the resolved rules' check, so a caller that asserts
// ContentRulesChecker on the lazy rules reaches the registered engine's. Rules
// that offer no check are asked through PrepareCreate.
func (l lazyContentRules) CheckCreate(ctx context.Context, sc *Schema, data map[string]any) (map[string]any, []SchemaValidationError, error) {
	r := l.now()
	if c, ok := r.(ContentRulesChecker); ok {
		return c.CheckCreate(ctx, sc, data)
	}
	return r.PrepareCreate(ctx, sc, data)
}

// CheckPatch forwards to the resolved rules' check, and asks ValidatePatch
// when they offer none.
func (l lazyContentRules) CheckPatch(ctx context.Context, sc *Schema, patch, current map[string]any) ([]SchemaValidationError, error) {
	r := l.now()
	if c, ok := r.(ContentRulesChecker); ok {
		return c.CheckPatch(ctx, sc, patch, current)
	}
	return r.ValidatePatch(ctx, sc, patch, current)
}

// SchemaSourceOf reads definitions from a SchemaEngine by decoding what Get
// and List answer. It is the fallback for an engine that does not provide a
// SchemaSource of its own, so every engine can feed the content path whether
// or not its author thought about that path.
//
// A nil engine reads as no engine, so every call fails with ErrNoSchemaEngine
// rather than panicking on a registration that has not happened yet.
func SchemaSourceOf(e SchemaEngine) SchemaSource {
	if e == nil {
		return AbsentSchemaSource{}
	}
	if p, ok := e.(SchemaSourceProvider); ok {
		if s := p.SchemaSource(); s != nil {
			return s
		}
	}
	return decodingSchemaSource{engine: e}
}

type decodingSchemaSource struct {
	engine SchemaEngine
}

func (d decodingSchemaSource) GetByName(ctx context.Context, name string) (*Schema, error) {
	raw, err := d.engine.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	var sc Schema
	if err := json.Unmarshal(raw, &sc); err != nil {
		return nil, fmt.Errorf("decode schema %q: %w", name, err)
	}
	return &sc, nil
}

func (d decodingSchemaSource) List(ctx context.Context) ([]*Schema, error) {
	raws, err := d.engine.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*Schema, 0, len(raws))
	for i, raw := range raws {
		var sc Schema
		if err := json.Unmarshal(raw, &sc); err != nil {
			return nil, fmt.Errorf("decode schema %d: %w", i, err)
		}
		out = append(out, &sc)
	}
	return out, nil
}
