package schemaimport_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/testsupply/schemaengine"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugintest"
	"github.com/lyeve-labs/lyeve-core/pkg/schemaimport"
)

// The engine reads a relation without a relation_type as a belongs_to, so its
// table holds a foreign key. An import that did not count it created the table
// before the one it references and stopped there.
func TestApplyBundle_AnUntypedRelationWaitsForItsTarget(t *testing.T) {
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		ctx := context.Background()
		b, err := schemaimport.ParseBundle([]byte(`
schemas:
  - name: import_articles
    fields: [{name: writer, field_type: relation, relation_to: import_writers}]
  - name: import_writers
    fields: [{name: name, field_type: text}]
`))
		require.NoError(t, err)
		eng := schemaengine.New(host)
		plan, err := schemaimport.ApplyBundle(ctx, eng, b)
		require.NoError(t, err)
		require.Len(t, plan.Schemas, 2)
		assert.Equal(t, "import_writers", plan.Schemas[0].Name)
		stored, err := eng.List(ctx)
		require.NoError(t, err)
		assert.Len(t, stored, 2)
	})
}

// Two types that point at each other take two passes, with the type left out on
// both sides too, and the import then reads back as unchanged.
func TestApplyBundle_UntypedRelationsCanFormACycle(t *testing.T) {
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		ctx := context.Background()
		b, err := schemaimport.ParseBundle([]byte(`
schemas:
  - name: import_teams
    fields: [{name: lead, field_type: relation, relation_to: import_people}, {name: title, field_type: text}]
  - name: import_people
    fields: [{name: team, field_type: relation, relation_to: import_teams}, {name: title, field_type: text}]
`))
		require.NoError(t, err)
		eng := schemaengine.New(host)
		plan, err := schemaimport.ApplyBundle(ctx, eng, b)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"import_teams", "import_people"}, plan.SecondPass)
		again, err := schemaimport.PlanImport(ctx, eng, b)
		require.NoError(t, err)
		assert.Zero(t, again.Changes())
	})
}

// A target that neither the import nor the install holds blocks the import
// before anything is applied, also without a relation_type.
func TestPlanImport_NamesTheMissingTargetOfAnUntypedRelation(t *testing.T) {
	b, err := schemaimport.ParseBundle([]byte(`
schemas:
  - name: articles
    fields: [{name: writer, field_type: relation, relation_to: writers}]
`))
	require.NoError(t, err)
	plan, err := schemaimport.PlanImport(context.Background(), schemaengine.New(nil), b)
	require.NoError(t, err)
	require.Len(t, plan.Schemas, 1)
	assert.Equal(t, []string{"writers"}, plan.Schemas[0].Missing)
	assert.Equal(t, []string{"articles"}, plan.Blocked())
}
