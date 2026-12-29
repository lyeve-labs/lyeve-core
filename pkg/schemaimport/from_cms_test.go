package schemaimport

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/domain"
)

// noteFor joins the messages recorded against one field, or "".
func noteFor(conv *Conversion, schema, field string) string {
	var out []string
	for _, n := range conv.Notes {
		if n.Schema == schema && n.Field == field {
			out = append(out, n.Message)
		}
	}
	return strings.Join(out, "\n")
}

// schemaNotes joins the messages recorded against a schema rather than one
// of its fields.
func schemaNotes(conv *Conversion, schema string) string {
	var out []string
	for _, n := range conv.Notes {
		if n.Schema == schema && n.Field == "" {
			out = append(out, n.Message)
		}
	}
	return strings.Join(out, "\n")
}

// Strapi

func TestFromStrapi_MapsAttributeTypes(t *testing.T) {
	conv, err := FromStrapi([]byte(`{
	  "kind": "collectionType",
	  "collectionName": "articles",
	  "info": {"singularName": "article", "displayName": "Article"},
	  "attributes": {
	    "title":     {"type": "string", "required": true},
	    "body":      {"type": "richtext"},
	    "contact":   {"type": "email"},
	    "slug":      {"type": "uid"},
	    "views":     {"type": "integer"},
	    "price":     {"type": "decimal"},
	    "live":      {"type": "boolean"},
	    "born":      {"type": "date"},
	    "seen":      {"type": "datetime"},
	    "payload":   {"type": "json"},
	    "cover":     {"type": "media"},
	    "kind":      {"type": "enumeration"}
	  }
	}`))
	require.NoError(t, err)

	s := schemaByName(t, conv.Bundle, "article")
	assert.Equal(t, "Article", s.DisplayName)

	want := map[string]string{
		"title": "text", "body": "rich_text", "contact": "email", "slug": "text",
		"views": "integer", "price": "decimal", "live": "boolean", "born": "date",
		"seen": "datetime", "payload": "json", "cover": "media", "kind": "text",
	}
	for name, fieldType := range want {
		assert.Equal(t, fieldType, fieldByName(t, s, name).FieldType, "attribute %q", name)
	}
	assert.True(t, fieldByName(t, s, "title").Required)
	assert.True(t, fieldByName(t, s, "slug").Unique, "a Strapi uid is a unique slug")
	assert.Contains(t, noteFor(conv, "article", "kind"), "not enforced by the column")
}

// A source's number type maps to the field type that holds its values
// exactly: whole numbers to integer and fixed-point decimals to decimal. A
// float stays number. A Strapi decimal names no precision or scale, so it
// takes the defaults and the report says so.
func TestImporters_MapNumberTypes(t *testing.T) {
	strapi := func(attrType string) string {
		return `{"kind":"collectionType","info":{"singularName":"article"},
		  "attributes":{"amount":{"type":"` + attrType + `"}}}`
	}
	contentful := func(fieldType string) string {
		return `[{"sys":{"id":"article"},"fields":[{"id":"amount","type":"` + fieldType + `"}]}]`
	}
	wordpress := func(acfType string) string {
		return `[{"key":"group_1","title":"Article Fields",
		  "location":[[{"param":"post_type","operator":"==","value":"article"}]],
		  "fields":[{"name":"amount","type":"` + acfType + `"}]}]`
	}

	tests := []struct {
		name     string
		convert  func([]byte) (*Conversion, error)
		input    string
		want     string
		wantNote string
	}{
		{name: "strapi integer", convert: FromStrapi, input: strapi("integer"), want: "integer"},
		{name: "strapi biginteger", convert: FromStrapi, input: strapi("biginteger"), want: "integer"},
		{name: "strapi decimal", convert: FromStrapi, input: strapi("decimal"), want: "decimal", wantNote: "decimal(18,2)"},
		{name: "strapi float", convert: FromStrapi, input: strapi("float"), want: "number"},
		{name: "contentful Integer", convert: FromContentful, input: contentful("Integer"), want: "integer"},
		{name: "contentful Number", convert: FromContentful, input: contentful("Number"), want: "number"},
		{name: "wordpress number", convert: FromWordPress, input: wordpress("number"), want: "number"},
		{name: "wordpress range", convert: FromWordPress, input: wordpress("range"), want: "number"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conv, err := tt.convert([]byte(tt.input))
			require.NoError(t, err)

			f := fieldByName(t, schemaByName(t, conv.Bundle, "article"), "amount")
			assert.Equal(t, tt.want, f.FieldType)
			if tt.want == "decimal" {
				require.NotNil(t, f.Precision, "the importer names the precision")
				require.NotNil(t, f.Scale, "the importer names the scale")
				assert.Equal(t, 18, *f.Precision)
				assert.Equal(t, 2, *f.Scale)
			}
			if tt.wantNote == "" {
				assert.Empty(t, noteFor(conv, "article", "amount"))
			} else {
				assert.Contains(t, noteFor(conv, "article", "amount"), tt.wantNote)
			}
		})
	}
}

// A default is read exactly and held to the field's new type. One that does
// not fit is dropped and reported, because the schema engine refuses a
// definition whose default it could not store, and one refused definition
// fails the whole import.
func TestFromStrapi_NumberDefaults(t *testing.T) {
	tests := []struct {
		name     string
		attr     string
		want     any
		wantNote string
	}{
		{name: "biginteger past 2^53 keeps every digit", attr: `{"type":"biginteger","default":9007199254740993}`, want: int64(9007199254740993)},
		{name: "integer default is an int64", attr: `{"type":"integer","default":5}`, want: int64(5)},
		{name: "biginteger past int64 is dropped", attr: `{"type":"biginteger","default":9223372036854775808}`, wantNote: "default 9223372036854775808 dropped"},
		{name: "integer with a fraction is dropped", attr: `{"type":"integer","default":1.5}`, wantNote: "default 1.5 dropped"},
		{name: "decimal takes the field's scale", attr: `{"type":"decimal","default":19.9}`, want: "19.90"},
		{name: "decimal with three fractional digits is dropped", attr: `{"type":"decimal","default":1.005}`, wantNote: "default 1.005 dropped"},
		{name: "float keeps its default", attr: `{"type":"float","default":1.5}`, want: 1.5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conv, err := FromStrapi([]byte(`{"kind":"collectionType","info":{"singularName":"article"},
			  "attributes":{"amount":` + tt.attr + `}}`))
			require.NoError(t, err)

			f := fieldByName(t, schemaByName(t, conv.Bundle, "article"), "amount")
			assert.Equal(t, tt.want, f.Default)
			if tt.wantNote == "" {
				assert.NotContains(t, noteFor(conv, "article", "amount"), "default")
			} else {
				assert.Contains(t, noteFor(conv, "article", "amount"), tt.wantNote)
			}
		})
	}
}

func TestFromStrapi_MapsRelationCardinality(t *testing.T) {
	conv, err := FromStrapi([]byte(`[
	  {"info":{"singularName":"article"},"attributes":{
	     "author":   {"type":"relation","relation":"manyToOne","target":"api::person.person"},
	     "cover":    {"type":"relation","relation":"oneToOne","target":"api::person.person"},
	     "comments": {"type":"relation","relation":"oneToMany","target":"api::person.person"},
	     "tags":     {"type":"relation","relation":"manyToMany","target":"api::person.person"}
	  }},
	  {"info":{"singularName":"person"},"attributes":{"name":{"type":"string"}}}
	]`))
	require.NoError(t, err)

	s := schemaByName(t, conv.Bundle, "article")
	assert.Equal(t, domain.RelBelongsTo, fieldByName(t, s, "author").RelationType)
	assert.Equal(t, domain.RelBelongsTo, fieldByName(t, s, "cover").RelationType)
	assert.Equal(t, domain.RelHasMany, fieldByName(t, s, "comments").RelationType)
	assert.Equal(t, domain.RelManyToMany, fieldByName(t, s, "tags").RelationType)
	assert.Equal(t, "person", fieldByName(t, s, "author").RelationTo, "the target UID reduces to a name")
}

func TestFromStrapi_DropsPasswords(t *testing.T) {
	conv, err := FromStrapi([]byte(`{"info":{"singularName":"account"},"attributes":{
	   "email":{"type":"email"},"password":{"type":"password"}}}`))
	require.NoError(t, err)

	s := schemaByName(t, conv.Bundle, "account")
	assert.NotContains(t, fieldNames(s), "password")
	assert.Contains(t, noteFor(conv, "account", "password"), "not carried between systems")
}

func TestFromStrapi_ReportsComponentsAndDynamicZones(t *testing.T) {
	conv, err := FromStrapi([]byte(`{"info":{"singularName":"page"},"attributes":{
	   "hero":   {"type":"component","component":"blocks.hero"},
	   "blocks": {"type":"dynamiczone"}}}`))
	require.NoError(t, err)

	s := schemaByName(t, conv.Bundle, "page")
	assert.Equal(t, "json", fieldByName(t, s, "hero").FieldType)
	assert.Equal(t, "json", fieldByName(t, s, "blocks").FieldType)
	assert.Contains(t, noteFor(conv, "page", "hero"), "not as related tables")
	assert.Contains(t, noteFor(conv, "page", "blocks"), "no fixed shape")
}

func TestFromStrapi_SingleTypeIsReported(t *testing.T) {
	// This engine has no single-type constraint, so importing one silently
	// would leave the operator expecting a rule that is not there.
	conv, err := FromStrapi([]byte(`{"kind":"singleType","info":{"singularName":"homepage"},
	   "attributes":{"title":{"type":"string"}}}`))
	require.NoError(t, err)
	assert.Contains(t, noteFor(conv, "homepage", ""), "limit it to one entry")
}

func TestFromStrapi_CarriesDraftAndPublish(t *testing.T) {
	// Draft and publish decides whether an entry is public, so a type that
	// lost it would publish every entry written into it.
	conv, err := FromStrapi([]byte(`[
	  {"info":{"singularName":"case-study"},"options":{"draftAndPublish":true},
	   "attributes":{"title":{"type":"string"}}},
	  {"info":{"singularName":"tag"},"options":{"draftAndPublish":false},
	   "attributes":{"label":{"type":"string"}}},
	  {"info":{"singularName":"author"},
	   "attributes":{"name":{"type":"string"}}}]`))
	require.NoError(t, err)

	assert.True(t, schemaByName(t, conv.Bundle, "case_study").WithDraftPublish)
	assert.False(t, schemaByName(t, conv.Bundle, "tag").WithDraftPublish)
	assert.False(t, schemaByName(t, conv.Bundle, "author").WithDraftPublish,
		"a schema with no options block converts as before")
}

func TestFromStrapi_RejectsUnrecognizedInput(t *testing.T) {
	_, err := FromStrapi([]byte(`"just a string"`))
	require.Error(t, err)
}

func TestStrapiTarget(t *testing.T) {
	assert.Equal(t, "person", strapiTarget("api::person.person"))
	assert.Equal(t, "author", strapiTarget("api::blog.author"))
	assert.Equal(t, "person", strapiTarget("person"))
	assert.Equal(t, "", strapiTarget(""))
}

// Contentful

func TestFromContentful_MapsFieldTypes(t *testing.T) {
	conv, err := FromContentful([]byte(`{"contentTypes":[{
	  "sys": {"id": "article"},
	  "name": "Article",
	  "fields": [
	    {"id":"title","type":"Symbol","required":true},
	    {"id":"body","type":"Text"},
	    {"id":"rich","type":"RichText"},
	    {"id":"views","type":"Integer"},
	    {"id":"score","type":"Number"},
	    {"id":"live","type":"Boolean"},
	    {"id":"seen","type":"Date"},
	    {"id":"meta","type":"Object"},
	    {"id":"place","type":"Location"},
	    {"id":"cover","type":"Link","linkType":"Asset"}
	  ]}]}`))
	require.NoError(t, err)

	s := schemaByName(t, conv.Bundle, "article")
	want := map[string]string{
		"title": "text", "body": "rich_text", "rich": "json", "views": "integer",
		"score": "number", "live": "boolean", "seen": "datetime",
		"meta": "json", "place": "json", "cover": "media",
	}
	for name, fieldType := range want {
		assert.Equal(t, fieldType, fieldByName(t, s, name).FieldType, "field %q", name)
	}
	assert.True(t, fieldByName(t, s, "title").Required)
}

func TestFromContentful_LinksBecomeRelations(t *testing.T) {
	conv, err := FromContentful([]byte(`[
	  {"sys":{"id":"article"},"fields":[
	    {"id":"author","type":"Link","linkType":"Entry",
	     "validations":[{"linkContentType":["person"]}]},
	    {"id":"tags","type":"Array","items":{"type":"Link","linkType":"Entry",
	     "validations":[{"linkContentType":["person"]}]}}
	  ]},
	  {"sys":{"id":"person"},"fields":[{"id":"name","type":"Symbol"}]}
	]`))
	require.NoError(t, err)

	s := schemaByName(t, conv.Bundle, "article")
	assert.Equal(t, domain.RelBelongsTo, fieldByName(t, s, "author").RelationType)
	assert.Equal(t, "person", fieldByName(t, s, "author").RelationTo)
	assert.Equal(t, domain.RelManyToMany, fieldByName(t, s, "tags").RelationType)
}

func TestFromContentful_CarriesDraftAndPublish(t *testing.T) {
	// Every Contentful entry is drafted and published, so a type converted
	// without draft and publish would publish every entry written into it.
	conv, err := FromContentful([]byte(`[
	  {"sys":{"id":"article"},"fields":[{"id":"title","type":"Symbol","localized":true}]},
	  {"sys":{"id":"person"},"fields":[{"id":"name","type":"Symbol"}]}
	]`))
	require.NoError(t, err)

	for _, name := range []string{"article", "person"} {
		assert.True(t, schemaByName(t, conv.Bundle, name).WithDraftPublish, "content type %q", name)
		assert.Contains(t, schemaNotes(conv, name), "draft and publish",
			"the plan does not say how entry state maps onto %q", name)
	}
}

func TestFromContentful_AmbiguousLinkIsReported(t *testing.T) {
	// A link accepting several content types has no single relation target.
	conv, err := FromContentful([]byte(`[
	  {"sys":{"id":"article"},"fields":[
	    {"id":"related","type":"Link","linkType":"Entry",
	     "validations":[{"linkContentType":["person","company"]}]}]},
	  {"sys":{"id":"person"},"fields":[{"id":"name","type":"Symbol"}]},
	  {"sys":{"id":"company"},"fields":[{"id":"name","type":"Symbol"}]}
	]`))
	require.NoError(t, err)

	assert.Equal(t, "json", fieldByName(t, schemaByName(t, conv.Bundle, "article"), "related").FieldType)
	assert.Contains(t, noteFor(conv, "article", "related"), "several content types")
}

func TestFromContentful_LocalizedTurnsOnLocalization(t *testing.T) {
	conv, err := FromContentful([]byte(`[{"sys":{"id":"article"},"fields":[
	   {"id":"title","type":"Symbol","localized":true}]}]`))
	require.NoError(t, err)

	s := schemaByName(t, conv.Bundle, "article")
	assert.True(t, s.WithLocalization)
	assert.Contains(t, schemaNotes(conv, "article"), "one row per locale")
}

// Contentful marks translation per field, and so does this engine. A field
// it cannot translate keeps its value and loses the mark, with a note naming
// why, because one refused field would otherwise fail the whole import.
func TestFromContentful_LocalizedMarksTheField(t *testing.T) {
	conv, err := FromContentful([]byte(`[{"sys":{"id":"article"},"fields":[
	   {"id":"title","type":"Symbol","localized":true},
	   {"id":"body","type":"Text","localized":true},
	   {"id":"slug","type":"Symbol","localized":true,"validations":[{"unique":true}]},
	   {"id":"rank","type":"Integer","localized":true},
	   {"id":"summary","type":"Symbol"}]}]`))
	require.NoError(t, err)

	s := schemaByName(t, conv.Bundle, "article")
	assert.True(t, fieldByName(t, s, "title").Localized)
	assert.True(t, fieldByName(t, s, "body").Localized)
	assert.False(t, fieldByName(t, s, "summary").Localized)

	assert.False(t, fieldByName(t, s, "slug").Localized)
	// The note names the cause and leaves out the refusal's advice, which is
	// to turn localization off, as the import already did.
	assert.Equal(t, "Localized in Contentful and imported unlocalized. A unique field cannot be localized, "+
		"because each language would hold its own value under one constraint.", noteFor(conv, "article", "slug"))
	assert.False(t, fieldByName(t, s, "rank").Localized)
	assert.Equal(t, `Localized in Contentful and imported unlocalized. A field of type "integer" cannot be localized.`,
		noteFor(conv, "article", "rank"))
}

func TestFromContentful_OmittedFieldsAreSkipped(t *testing.T) {
	conv, err := FromContentful([]byte(`[{"sys":{"id":"article"},"fields":[
	   {"id":"title","type":"Symbol"},
	   {"id":"legacy","type":"Symbol","omitted":true}]}]`))
	require.NoError(t, err)

	assert.NotContains(t, fieldNames(schemaByName(t, conv.Bundle, "article")), "legacy")
}

func TestFromContentful_UniqueValidationCarriesOver(t *testing.T) {
	conv, err := FromContentful([]byte(`[{"sys":{"id":"article"},"fields":[
	   {"id":"slug","type":"Symbol","validations":[{"unique":true}]}]}]`))
	require.NoError(t, err)

	assert.True(t, fieldByName(t, schemaByName(t, conv.Bundle, "article"), "slug").Unique)
}

// WordPress

func TestFromWordPress_AddsCoreFieldsAndACFFields(t *testing.T) {
	conv, err := FromWordPress([]byte(`[{
	  "key": "group_1",
	  "title": "Article Fields",
	  "location": [[{"param":"post_type","operator":"==","value":"article"}]],
	  "fields": [
	    {"name":"subtitle","type":"text","required":1},
	    {"name":"summary","type":"textarea"},
	    {"name":"details","type":"wysiwyg"},
	    {"name":"rank","type":"number"},
	    {"name":"featured","type":"true_false"},
	    {"name":"contact","type":"email"},
	    {"name":"hero","type":"image"},
	    {"name":"event_on","type":"date_picker"},
	    {"name":"shade","type":"color_picker"}
	  ]}]`))
	require.NoError(t, err)

	s := schemaByName(t, conv.Bundle, "article")

	// Without the core columns an imported type holds custom fields hanging off
	// nothing.
	for _, core := range []string{"title", "slug", "content", "excerpt", "published_at"} {
		assert.Contains(t, fieldNames(s), core, "core WordPress field %q", core)
	}

	want := map[string]string{
		"subtitle": "text", "summary": "text", "details": "rich_text",
		"rank": "number", "featured": "boolean", "contact": "email",
		"hero": "media", "event_on": "date", "shade": "text",
	}
	for name, fieldType := range want {
		assert.Equal(t, fieldType, fieldByName(t, s, name).FieldType, "ACF field %q", name)
	}
	assert.True(t, fieldByName(t, s, "subtitle").Required, "ACF writes required as 1")
}

func TestFromWordPress_MapsPostStatusOntoDraftAndPublish(t *testing.T) {
	// The engine keeps an entry's state in _status, which public reads filter
	// on. A plain status column is read by nothing, so a draft post imported
	// into it would be public.
	conv, err := FromWordPress([]byte(`[{"title":"A",
	  "location":[[{"param":"post_type","value":"article"}]],
	  "fields":[{"name":"subtitle","type":"text"}]}]`))
	require.NoError(t, err)

	s := schemaByName(t, conv.Bundle, "article")
	assert.True(t, s.WithDraftPublish, "a post type converts without draft and publish")
	assert.NotContains(t, fieldNames(s), "status",
		"post status imports as a second status column that public reads ignore")

	notes := schemaNotes(conv, "article")
	assert.Contains(t, notes, `only "publish" imports as published`)
	for _, status := range []string{"draft", "pending", "private", "future"} {
		assert.Contains(t, notes, status, "the plan does not say what becomes of %q posts", status)
	}
}

func TestFromWordPress_RelationFields(t *testing.T) {
	conv, err := FromWordPress([]byte(`[
	  {"title":"A","location":[[{"param":"post_type","operator":"==","value":"article"}]],
	   "fields":[
	     {"name":"author","type":"post_object","post_type":["person"]},
	     {"name":"related","type":"relationship","post_type":["person"]},
	     {"name":"many","type":"post_object","post_type":["person"],"multiple":1}
	   ]},
	  {"title":"P","location":[[{"param":"post_type","operator":"==","value":"person"}]],
	   "fields":[{"name":"bio","type":"textarea"}]}
	]`))
	require.NoError(t, err)

	s := schemaByName(t, conv.Bundle, "article")
	assert.Equal(t, domain.RelBelongsTo, fieldByName(t, s, "author").RelationType)
	assert.Equal(t, domain.RelManyToMany, fieldByName(t, s, "related").RelationType,
		"a relationship field always holds several")
	assert.Equal(t, domain.RelManyToMany, fieldByName(t, s, "many").RelationType,
		"multiple makes a post_object hold several")
}

func TestFromWordPress_LayoutFieldsStoreNothing(t *testing.T) {
	conv, err := FromWordPress([]byte(`[{"title":"A",
	  "location":[[{"param":"post_type","value":"article"}]],
	  "fields":[{"name":"tab1","type":"tab"},{"name":"note","type":"message"},
	            {"name":"real","type":"text"}]}]`))
	require.NoError(t, err)

	names := fieldNames(schemaByName(t, conv.Bundle, "article"))
	assert.Contains(t, names, "real")
	assert.NotContains(t, names, "tab1")
	assert.NotContains(t, names, "note")
}

func TestFromWordPress_NonPostTypeLocationIsReported(t *testing.T) {
	// A group attached to an options page has no table to land in.
	_, err := FromWordPress([]byte(`[{"title":"Site Options",
	  "location":[[{"param":"options_page","operator":"==","value":"theme-settings"}]],
	  "fields":[{"name":"logo","type":"image"}]}]`))
	require.Error(t, err, "nothing importable means nothing to import")
	assert.Contains(t, err.Error(), "no post types found")
}

func TestFromWordPress_ReadsTypeListingAlongsideGroups(t *testing.T) {
	conv, err := FromWordPress([]byte(`{
	  "types": {"article": {"slug":"article","name":"Articles"},
	            "page":    {"slug":"page","name":"Pages"}},
	  "acf": [{"title":"A","location":[[{"param":"post_type","value":"article"}]],
	           "fields":[{"name":"subtitle","type":"text"}]}]
	}`))
	require.NoError(t, err)

	require.Len(t, conv.Bundle.Schemas, 2)
	assert.Equal(t, "Articles", schemaByName(t, conv.Bundle, "article").DisplayName)
	assert.Contains(t, fieldNames(schemaByName(t, conv.Bundle, "article")), "subtitle")
	assert.Contains(t, fieldNames(schemaByName(t, conv.Bundle, "page")), "title",
		"a post type with no field group still gets the core columns")
}

func TestTruthy(t *testing.T) {
	tests := []struct {
		in   any
		want bool
	}{
		{true, true}, {false, false},
		{1.0, true}, {0.0, false},
		{"1", true}, {"0", false},
		{"true", true}, {"yes", true}, {"", false},
		{nil, false},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, truthy(tc.in), "truthy(%#v)", tc.in)
	}
}
