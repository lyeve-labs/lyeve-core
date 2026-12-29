package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The refusal is shown to the person who marked the field, so it says what is
// wrong and what to change, in whole sentences.
func TestLocalizedRefusal_Sentences(t *testing.T) {
	tests := []struct {
		name  string
		field SchemaField
		want  string
	}{
		{"unmarked", SchemaField{FieldType: "integer"}, ""},
		{"localizable", SchemaField{FieldType: "text", Localized: true}, ""},
		{
			"type that cannot be localized",
			SchemaField{FieldType: "integer", Localized: true},
			`A field of type "integer" cannot be localized. Turn off localization for this field, or change its type to one of rich_text, text, url.`,
		},
		{
			"unique field",
			SchemaField{FieldType: "text", Localized: true, Unique: true},
			"A unique field cannot be localized, because each language would hold its own value under one constraint. Turn off localization for this field, or let its values repeat.",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, LocalizedRefusal(tc.field))
		})
	}
}
