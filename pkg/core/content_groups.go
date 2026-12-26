package core

// MaxContentGroups is the most groups a count of content answers. A relation
// can name any number of entries, so a count that holds more says so.
const MaxContentGroups = 200

// GroupableField reports whether a count of content may be split by f: a text
// field that declares options, a boolean, or a belongs_to relation, which
// groups by the key it stores. Each holds values that repeat and that every
// dialect compares alike. Any other field gives about one group for each
// entry, or none a column holds.
func GroupableField(f SchemaField) bool {
	switch f.FieldType {
	case "text":
		return len(f.Options) > 0
	case "boolean":
		return true
	case "relation":
		return f.RelationType == RelBelongsTo || f.RelationType == ""
	}
	return false
}
