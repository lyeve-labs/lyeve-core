package core

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Schema defines the structure of a content type.
//
// This is the definition only: the fields a content type declares and the
// naming conventions its storage follows. Generating or applying DDL from a
// definition is the schema engine's work and is reached through SchemaEngine.
type Schema struct {
	Name             string        `json:"name"`
	DisplayName      string        `json:"display_name"`
	Fields           []SchemaField `json:"fields"`
	WithCreatedAt    bool          `json:"with_created_at,omitempty"`
	WithUpdatedAt    bool          `json:"with_updated_at,omitempty"`
	WithSoftDelete   bool          `json:"with_soft_delete,omitempty"`   // adds deleted_at TIMESTAMPTZ. Delete soft-deletes
	WithDraftPublish bool          `json:"with_draft_publish,omitempty"` // adds _status TEXT DEFAULT 'published'
	WithLocalization bool          `json:"with_localization,omitempty"`  // adds _locale TEXT DEFAULT 'en'

	// WithOwner keeps the account that created each row in ContentOwnerKey, a
	// nullable column of the dialect's UUID type, indexed after tenant_id. A
	// caller below admin then reaches only the rows a RowScoper answers.
	WithOwner bool `json:"with_owner,omitempty"`

	// WithOrganization keeps the organization of the account that created each
	// row in ContentOrgKey, a nullable column of the dialect's UUID type,
	// indexed after tenant_id. It is allowed only beside WithOwner.
	WithOrganization bool `json:"with_organization,omitempty"`

	// Transports says which transports serve this schema and whether they may
	// write through it. Absent, or an absent key inside it, is read-write, so
	// a definition that never mentions transports is served read-write
	// everywhere. See SchemaTransports.
	Transports SchemaTransports `json:"transports,omitempty"`

	// PublicDelivery opens the schema's published entries to the public
	// delivery routes, which read no credential and answer in a form a
	// shared cache may keep. Absent is false, so a definition written before
	// the mark existed stays closed. It generates no DDL.
	PublicDelivery bool `json:"public_delivery,omitempty"`

	// CrossFieldValidation is a list of cross-field validation rules.
	// Each rule operates on two or more fields, for example "date_to must be
	// greater than or equal to date_from".
	CrossFieldValidation []CrossFieldRule `json:"cross_field_validation,omitempty"`

	// CustomValidators registers user-defined validation functions by name.
	// Custom rules in ValidationRule reference these names via rule="custom:<name>".
	CustomValidators []CustomValidator `json:"custom_validators,omitempty"`

	// Indexes are indexes over two or more fields, each built as the schema
	// engine builds a field's own index. One marked Unique refuses a second
	// entry holding the same values in all of its fields. It generates DDL.
	Indexes []SchemaIndex `json:"indexes,omitempty"`

	// FormatVersion names the version of this definition format a request
	// was written for. Absent means the current one. It generates no DDL.
	FormatVersion int `json:"format_version,omitempty"`
}

// KeepsPrivateRows reports whether each row of the type belongs to someone: an
// account, an organization or both. Rules that cannot say which rows a caller
// reaches open none of such a type, and public delivery never serves it.
func (s *Schema) KeepsPrivateRows() bool { return s.WithOwner || s.WithOrganization }

// SchemaIndex is an index a Schema declares over two or more of its fields,
// in the order they are given.
type SchemaIndex struct {
	Fields []string `json:"fields"`
	Unique bool     `json:"unique,omitempty"`
}

// SchemaField is one column or property within a Schema.
type SchemaField struct {
	Name      string `json:"name"`
	FieldType string `json:"field_type"` // text, slug, number, integer, decimal, boolean, datetime, json, relation, media, email, uid
	Required  bool   `json:"required"`
	Unique    bool   `json:"unique"`
	Indexed   bool   `json:"indexed"`
	Default   any    `json:"default,omitempty"`

	// Precision and Scale size a decimal field (DecimalSpec answers the
	// defaults). They are pointers because a scale of 0 is a real scale,
	// which omitempty on a plain int would drop.
	Precision *int `json:"precision,omitempty"`
	Scale     *int `json:"scale,omitempty"`

	// Format says what a rich_text field stores: RichTextFormatHTML or
	// RichTextFormatDocument. Empty is HTML, so a definition written before
	// the option existed means what it always meant. It generates no DDL.
	Format string `json:"format,omitempty"`

	// Validation rules applied when content is created or updated.
	// Only enforced when the field holds a value, unless Required.
	Validation []ValidationRule `json:"validation,omitempty"`

	// Relation fields
	RelationTo   string `json:"relation_to,omitempty"`   // referenced schema name
	RelationType string `json:"relation_type,omitempty"` // belongs_to | has_one | has_many | many_to_many
	// RelationThrough overrides the auto-derived pivot table name for many_to_many.
	RelationThrough string `json:"relation_through,omitempty"`
	// RelationFKName overrides the auto-derived FK column name for belongs_to and has_one.
	RelationFKName string `json:"relation_fk_name,omitempty"`

	// System marks fields managed by the engine, such as id, which users cannot edit.
	System bool `json:"system,omitempty"`

	// Localized marks a field whose value is translated per locale.
	//
	// It generates no DDL. A translation is stored apart from the content
	// table, one row per entry and locale, so marking a field changes no
	// column and runs no migration against tenant data. What it changes is
	// what an editor is offered: the translation panel renders exactly the
	// fields that carry the mark, and completeness is counted against them.
	//
	// LocalizedRefusal bounds it, and every validator refuses a field it
	// names rather than dropping the mark.
	Localized bool `json:"localized,omitempty"`

	// Private keeps the field out of every answer on the public delivery
	// routes, and a filter on it there is refused as one on an unknown
	// field. The credentialed content routes are unaffected. It generates
	// no DDL.
	Private bool `json:"private,omitempty"`

	// HelpText tells a person what to put in the field. A form that edits
	// the content type shows it under the field, and an assistant that
	// fills the field follows it. It generates no DDL.
	HelpText string `json:"help_text,omitempty"`

	// NoAI keeps the field away from every AI provider: an assistant never
	// reads its value and never fills it. It generates no DDL.
	NoAI bool `json:"no_ai,omitempty"`

	// Options are the values a text field may hold, so a client can offer
	// them as a choice and a write holding any other value is refused. It
	// generates no DDL.
	Options []string `json:"options,omitempty"`

	// Source names the text field a slug field is built from when a create
	// leaves the slug empty. An update never rebuilds it, so an address
	// built from the slug keeps working. It generates no DDL.
	Source string `json:"source,omitempty"`

	// ReadOnly fixes the field's value once the entry exists: a create may
	// set it or take its default, and an update that changes it is refused.
	// It generates no DDL.
	ReadOnly bool `json:"read_only,omitempty"`

	// Fields declares what a json field holds: an object with these fields,
	// or with Repeatable a list of such objects. Every write is checked
	// against them. The column stays json, so it generates no DDL.
	Fields []SchemaField `json:"fields,omitempty"`

	// Repeatable makes a json field with Fields hold a list of objects
	// rather than one. It generates no DDL.
	Repeatable bool `json:"repeatable,omitempty"`
}

// ValidationRule is a single field-level constraint.
// Rule is the validator name, such as "email", "url", "regex", "enum", "min"
// or "max". Params carries rule-specific parameters.
type ValidationRule struct {
	Rule   string         `json:"rule"`
	Params map[string]any `json:"params,omitempty"`
	// Message overrides the default i18n error message key.
	Message string `json:"message,omitempty"`
}

// CrossFieldRule is a validation rule that references multiple fields.
// Rule is the validator name, such as "required_with", "lt_field" or
// "gte_field". Targets lists the field names this rule depends on.
type CrossFieldRule struct {
	Rule    string         `json:"rule"`
	Params  map[string]any `json:"params,omitempty"`
	Targets []string       `json:"targets"`
	Message string         `json:"message,omitempty"`
}

// CustomValidator is a user-defined validation function registered at runtime.
// Name is a unique key used to look up the function, and Body is the
// validation expression a registered handler interprets.
type CustomValidator struct {
	Name string `json:"name"`
	Body string `json:"body"`
}

// RelationType describes the cardinality of a relation field.
//
//   - belongs_to: this table holds the FK column, {field}_id UUID
//   - has_one: the inverse of belongs_to, with no column on this table
//   - has_many: one-to-many, with no column on this table
//   - many_to_many: joined through the pivot table _pivot_{a}_{b}
type RelationType = string

const (
	// RelBelongsTo marks a field that holds the foreign key column.
	RelBelongsTo RelationType = "belongs_to"
	// RelHasOne marks a field that is the inverse of belongs_to.
	RelHasOne RelationType = "has_one"
	// RelHasMany marks a one-to-many relation field.
	RelHasMany RelationType = "has_many"
	// RelManyToMany marks a many-to-many relation via a pivot table.
	RelManyToMany RelationType = "many_to_many"
)

// PivotTableName returns the canonical pivot table name for a many-to-many
// relation between two schemas. The names are ordered alphabetically so the
// result does not depend on which side asks.
func PivotTableName(a, b string) string {
	an := strings.ToLower(strings.ReplaceAll(a, "-", "_"))
	bn := strings.ToLower(strings.ReplaceAll(b, "-", "_"))
	if an > bn {
		an, bn = bn, an
	}
	return "_pivot_" + an + "_" + bn
}

// PivotNameLimit is the longest pivot table name a new many_to_many is given.
// PostgreSQL keeps 63 bytes of a name and cuts the rest without an error, so
// two long names sharing their first 63 bytes would name one table and mix
// two relations' pairs in it. MySQL refuses a name past 64 characters. The
// strictest limit holds on every dialect, so a definition names the same
// table wherever it is applied.
const PivotNameLimit = 63

// pivotHashLen is how many hex characters of the hash a bounded name keeps.
const pivotHashLen = 8

// BoundedPivotTableName returns the name a pivot between a and b is created
// under when no table holds it yet: PivotTableName when that fits
// PivotNameLimit, and otherwise its first PivotNameLimit-9 characters, an
// underscore and the first 8 hex characters of its SHA-256. The same pair
// always bounds to the same name, and two long pairs that share a prefix
// still differ. Type names are ASCII, so characters and bytes count alike.
func BoundedPivotTableName(a, b string) string {
	natural := PivotTableName(a, b)
	if len(natural) <= PivotNameLimit {
		return natural
	}
	sum := sha256.Sum256([]byte(natural))
	return natural[:PivotNameLimit-pivotHashLen-1] + "_" + hex.EncodeToString(sum[:])[:pivotHashLen]
}

// ResolvePivotTable returns the table a many_to_many between a and b keeps
// its pairs in. A PivotTableName that fits PivotNameLimit is that table. A
// longer one is kept when present reports a table under it, because an
// install made before pivot names were bounded may hold one (MySQL at 64
// characters, SQL Server up to 128, PostgreSQL under the 63 bytes it cut the
// name to), and is BoundedPivotTableName otherwise. The schema engine and the
// content store both resolve through it, so they name one table. present is
// asked only about a name past the limit.
func ResolvePivotTable(a, b string, present func(name string) (bool, error)) (string, error) {
	natural := PivotTableName(a, b)
	if len(natural) <= PivotNameLimit {
		return natural, nil
	}
	ok, err := present(natural)
	if err != nil {
		return "", err
	}
	if ok {
		return natural, nil
	}
	return BoundedPivotTableName(a, b), nil
}

// FKColumn returns the FK column name for a belongs_to or has_one field.
// A non-empty override is used directly, otherwise the name is "{fieldName}_id".
func FKColumn(fieldName, override string) string {
	if override != "" {
		return override
	}
	return strings.ToLower(strings.ReplaceAll(fieldName, "-", "_")) + "_id"
}

// InverseKey is the column on target that a has_one or has_many f of the type
// source reads, and false when the definition gives none or target is nil:
//
//  1. relation_fk_name on f, which has to be the key column of a belongs_to
//     on target toward source.
//  2. Without it, the key column of the one belongs_to on target toward
//     source.
//  3. Without one, a declared field on target whose column is the legacy
//     <source>_id key. A system column never counts, so a type named tenant
//     does not read tenant_id.
//
// A belongs_to points toward source when its target has the table of source,
// whatever case it spells the name in. Two of them and no relation_fk_name
// give no key, since a guess would serve one relation's entries under the
// other.
func InverseKey(source string, f SchemaField, target *Schema) (string, bool) {
	if target == nil {
		return "", false
	}
	var back []string
	for _, tf := range target.Fields {
		if tf.FieldType == "relation" && (tf.RelationType == RelBelongsTo || tf.RelationType == "") && TableName(tf.RelationTo) == TableName(source) {
			back = append(back, storedColumn(tf))
		}
	}
	if f.RelationFKName != "" {
		for _, col := range back {
			if col == f.RelationFKName {
				return col, true
			}
		}
		return "", false
	}
	switch len(back) {
	case 0:
	case 1:
		return back[0], true
	default:
		return "", false
	}
	legacy := FKColumn(source, "")
	for _, tf := range target.Fields {
		if col := storedColumn(tf); !tf.System && col != "" && col == legacy {
			return col, true
		}
	}
	return "", false
}

// storedColumn is the column f is kept in: a belongs_to in its key column,
// the other relations in none, and every other field in its name.
func storedColumn(f SchemaField) string {
	if f.FieldType != "relation" {
		return f.Name
	}
	if f.RelationType == RelBelongsTo || f.RelationType == "" {
		return FKColumn(f.Name, f.RelationFKName)
	}
	return ""
}

// TableName returns the physical table name for a schema. Every
// per-collection table carries a leading underscore: _{name}. The engine's own
// sys_ tables are not affected.
func TableName(schemaName string) string {
	return "_" + strings.ToLower(strings.ReplaceAll(schemaName, "-", "_"))
}

// PopulateConfig defines how to populate relation fields on content responses.
// It is built from the query parameters populate and depth, then passed to the
// content store for execution.
type PopulateConfig struct {
	// Paths lists explicit relation fields to populate. Dot-notation nests:
	// "author", "author.avatar", "category.tags". "*" populates every relation
	// field at the current level, and "field.*" populates every nested
	// relation within a populated field.
	Paths []string

	// MaxDepth auto-populates relation fields up to this depth. The default of
	// 0 populates only the explicitly requested paths.
	MaxDepth int
}

// IsEmpty reports whether no population is configured.
func (pc PopulateConfig) IsEmpty() bool {
	return len(pc.Paths) == 0 && pc.MaxDepth == 0
}

// RelationFields returns the names of every relation-type field in a schema.
func RelationFields(fields []SchemaField) []string {
	var out []string
	for _, f := range fields {
		if f.FieldType == "relation" {
			out = append(out, f.Name)
		}
	}
	return out
}
