package api

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// writeOnceRules refuse a patch that changes a read-only field's stored value,
// as the schema plugin does. A field with no stored value may still be set.
type writeOnceRules struct{ *fixtureRules }

func (r writeOnceRules) ValidatePatch(ctx context.Context, sc *core.Schema, patch, current map[string]any) ([]core.SchemaValidationError, error) {
	for _, f := range sc.Fields {
		next, sent := patch[f.Name]
		stored := current[f.Name]
		if !f.ReadOnly || !sent || stored == nil || stored == "" || reflect.DeepEqual(next, stored) {
			continue
		}
		return []core.SchemaValidationError{{
			Field: f.Name, Code: "SCHEMA_VALIDATION_READ_ONLY", Rule: "read_only",
		}}, nil
	}
	return r.fixtureRules.ValidatePatch(ctx, sc, patch, current)
}

// A revision restore keeps the current value of every read-only field, and
// restores the other fields as before. The rules cannot tell a restore from an
// update, so without that a revision taken before the value was set would be
// refused for blanking it.
func TestContentHandler_RestoreRevision_KeepsReadOnlyValues(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"codes"}, func(t *testing.T, fx schemaContentFixture) {
		revs := &memRevisions{}
		h := *fx.content
		h.revisions = &revisionProvider{s: revs}
		h.rules = writeOnceRules{fx.rules}
		wired := fx
		wired.content = &h

		t.Run("a revision taken before the value was set", func(t *testing.T) {
			id := createdID(t, wired.create(t, "codes", map[string]any{"title": "First"}))
			require.Equal(t, http.StatusOK, wired.update(t, "codes", id, map[string]any{"sku": "ab-1"}).Code)
			require.Equal(t, http.StatusOK, wired.update(t, "codes", id, map[string]any{"title": "Second"}).Code)
			first := revs.rows[len(revs.rows)-2]
			require.Nil(t, first.Data["sku"], "the first revision predates the value")

			rr := wired.restoreRevision(t, &h, "codes", id, first.ID.String())
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			got := dataOf(t, wired.get(t, "codes", id))
			assert.Equal(t, "First", got["title"], "the other fields restore")
			assert.Equal(t, "ab-1", got["sku"], "the read-only value stays")
		})

		t.Run("a revision holding a value the entry does not", func(t *testing.T) {
			id := createdID(t, wired.create(t, "codes", map[string]any{"title": "First"}))
			recordID, err := uuid.Parse(id)
			require.NoError(t, err)
			rev := core.RecordRevision{
				ID: uuid.New(), SchemaName: "codes", RecordID: recordID,
				Data: map[string]any{"title": "Earlier", "sku": "zz-9"}, CreatedAt: time.Now(),
			}
			revs.mu.Lock()
			revs.rows = append(revs.rows, rev)
			revs.mu.Unlock()

			rr := wired.restoreRevision(t, &h, "codes", id, rev.ID.String())
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			got := dataOf(t, wired.get(t, "codes", id))
			assert.Equal(t, "Earlier", got["title"])
			assert.Nil(t, got["sku"], "the restore leaves out a read-only value the entry has none of")
		})
	})
}
