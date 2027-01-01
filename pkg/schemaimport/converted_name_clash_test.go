package schemaimport

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two types of a source can fold into one name here. The refusal names them as
// the file does, because the folded name is in no file.
func TestConverters_NameTheTwoTypesThatBecomeOne(t *testing.T) {
	const props = `{"type":"object","properties":{"a":{"type":"string"}}}`
	for name, tc := range map[string]struct {
		convert func([]byte) (*Conversion, error)
		doc     string
	}{
		"json-schema": {FromJSONSchema, `{"blogPost":` + props + `,"blog-post":` + props + `}`},
		"openapi":     {FromOpenAPI, `{"openapi":"3.0.0","components":{"schemas":{"blogPost":` + props + `,"blog-post":` + props + `}}}`},
		"strapi": {FromStrapi, `[{"kind":"collectionType","info":{"singularName":"blogPost"},"attributes":{"a":{"type":"string"}}},
			{"kind":"collectionType","info":{"singularName":"blog-post"},"attributes":{"a":{"type":"string"}}}]`},
		"contentful": {FromContentful, `{"contentTypes":[{"sys":{"id":"blogPost"},"name":"One","fields":[{"id":"a","type":"Symbol"}]},
			{"sys":{"id":"blog-post"},"name":"Two","fields":[{"id":"a","type":"Symbol"}]}]}`},
		"wordpress": {FromWordPress, `{"blogPost":{"slug":"blogPost","name":"One"},"blog-post":{"slug":"blog-post","name":"Two"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := tc.convert([]byte(tc.doc))
			require.Error(t, err)
			for _, want := range []string{name + ":", `"blogPost"`, `"blog-post"`, `both become "blog_post"`} {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}
