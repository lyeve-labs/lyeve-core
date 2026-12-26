package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGroupableField(t *testing.T) {
	for name, tc := range map[string]struct {
		field SchemaField
		want  bool
	}{
		"text with options":    {SchemaField{FieldType: "text", Options: []string{"open"}}, true},
		"boolean":              {SchemaField{FieldType: "boolean"}, true},
		"belongs_to":           {SchemaField{FieldType: "relation", RelationType: RelBelongsTo}, true},
		"relation of no type":  {SchemaField{FieldType: "relation"}, true},
		"text with no options": {SchemaField{FieldType: "text"}, false},
		"text, empty options":  {SchemaField{FieldType: "text", Options: []string{}}, false},
		"integer":              {SchemaField{FieldType: "integer"}, false},
		"datetime":             {SchemaField{FieldType: "datetime"}, false},
		"json":                 {SchemaField{FieldType: "json"}, false},
		"has_one":              {SchemaField{FieldType: "relation", RelationType: RelHasOne}, false},
		"has_many":             {SchemaField{FieldType: "relation", RelationType: RelHasMany}, false},
		"many_to_many":         {SchemaField{FieldType: "relation", RelationType: RelManyToMany}, false},
		"no type":              {SchemaField{}, false},
	} {
		assert.Equal(t, tc.want, GroupableField(tc.field), name)
	}
}
