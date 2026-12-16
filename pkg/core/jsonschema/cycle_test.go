package jsonschema

import (
	"reflect"
	"runtime/debug"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

type treeNode struct {
	Name     string     `json:"name"`
	Children []treeNode `json:"children,omitempty"`
	Parent   *treeNode  `json:"parent,omitempty"`
}

type cycleOuter struct {
	cycleInner
}

type cycleInner struct {
	Back []cycleOuter `json:"back"`
}

type configWithSchema struct {
	core.Schema
	Retries int `json:"retries"`
}

// generateWithin runs Generate with a lowered stack limit and a deadline. A
// walk that recurses through a type it is already inside then crashes or
// fails in moments instead of filling memory. After a timeout the limit stays
// low, so the runaway walk stops at it.
func generateWithin(t *testing.T, typ reflect.Type) map[string]any {
	t.Helper()
	prev := debug.SetMaxStack(16 << 20)
	done := make(chan map[string]any, 1)
	go func() { done <- Generate(typ) }()
	select {
	case s := <-done:
		debug.SetMaxStack(prev)
		return s
	case <-time.After(5 * time.Second):
		t.Fatalf("Generate(%v) did not return", typ)
		return nil
	}
}

func prop(t *testing.T, s map[string]any, name string) map[string]any {
	t.Helper()
	props, ok := s["properties"].(map[string]any)
	require.True(t, ok, "schema has properties")
	p, ok := props[name].(map[string]any)
	require.True(t, ok, "schema has property %q", name)
	return p
}

func TestGenerate_SelfReferenceAnswersAnOpenObject(t *testing.T) {
	s := generateWithin(t, reflect.TypeOf(treeNode{}))
	assert.Equal(t, map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		prop(t, s, "children"))
	assert.Equal(t, map[string]any{"oneOf": []any{
		map[string]any{"type": "object"},
		map[string]any{"type": "null"},
	}}, prop(t, s, "parent"))
}

func TestGenerate_CycleThroughAnEmbeddedStruct(t *testing.T) {
	s := generateWithin(t, reflect.TypeOf(cycleOuter{}))
	assert.Equal(t, map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		prop(t, s, "back"))
}

// A schema field holds its nested fields, so a config that embeds a schema
// expands one level of fields and answers an open object below it.
func TestGenerate_ConfigEmbeddingASchema(t *testing.T) {
	s := generateWithin(t, reflect.TypeOf(configWithSchema{}))
	assert.Equal(t, map[string]any{"type": "integer"}, prop(t, s, "retries"))
	fields := prop(t, s, "fields")
	field, ok := fields["items"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		prop(t, field, "fields"))
}
