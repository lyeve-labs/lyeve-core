package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/cache"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/internal/testhost"
	"github.com/lyeve-labs/lyeve-core/internal/testsupply/schemaengine"
	"github.com/lyeve-labs/lyeve-core/pkg/cluster"
)

// memoryHub carries every published message to every replica attached to it,
// the way a shared store does.
type memoryHub struct {
	mu       sync.Mutex
	delivers []func(context.Context, cluster.Message)
	sent     int
	joined   sync.WaitGroup
}

func (h *memoryHub) published() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sent
}

type memoryTransport struct{ hub *memoryHub }

func (t memoryTransport) Publish(ctx context.Context, m cluster.Message) error {
	t.hub.mu.Lock()
	ds := append([]func(context.Context, cluster.Message){}, t.hub.delivers...)
	t.hub.mu.Unlock()
	for _, d := range ds {
		d(ctx, m)
	}
	t.hub.mu.Lock()
	t.hub.sent++
	t.hub.mu.Unlock()
	return nil
}

func (t memoryTransport) Run(ctx context.Context, deliver func(context.Context, cluster.Message)) {
	t.hub.mu.Lock()
	t.hub.delivers = append(t.hub.delivers, deliver)
	t.hub.mu.Unlock()
	t.hub.joined.Done()
	<-ctx.Done()
}

// A delete removes the rows of other types that must point at the deleted
// one. Another replica that cached those rows, or a list of them, drops them
// once the delete is announced.
func TestReplicaSync_DeleteDropsTheCascadedRowsOnOtherReplicas(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, d := range []struct {
		name string
		open func(*testing.T) db.DB
	}{
		{"postgres", testdb.Postgres},
		{"mysql", testdb.MySQL},
		{"mssql", testdb.MSSQL},
	} {
		t.Run(d.name, func(t *testing.T) {
			if !testdb.ShouldTest(d.name) {
				t.Skipf("CI_DIALECT != %s", d.name)
			}
			pool := d.open(t)
			ctx := tenant.WithID(context.Background(), "t1")
			eng := schemaengine.New(testhost.New(pool))
			for _, sc := range []*domain.Schema{
				{Name: "rdf_parents", Fields: []domain.SchemaField{{Name: "name", FieldType: "text"}}},
				{Name: "rdf_children", Fields: []domain.SchemaField{
					{Name: "body", FieldType: "text"},
					{Name: "parent", FieldType: "relation", RelationType: domain.RelBelongsTo, RelationTo: "rdf_parents", Required: true},
				}},
			} {
				def, err := json.Marshal(sc)
				require.NoError(t, err)
				require.NoError(t, eng.Apply(context.Background(), sc.Name, def))
			}

			runCtx, stop := context.WithCancel(context.Background())
			t.Cleanup(stop)
			hub := &memoryHub{}
			hub.joined.Add(2)
			replica := func(id string) *db.ContentStore {
				r := newReplicaSync(id, slog.Default())
				cs := db.NewContentStoreWithCache(pool, eng.SchemaSource(),
					cache.NewMemory[string, *domain.Content](100, 0), cache.NewMemory[string, []*domain.Content](100, 0))
				r.wireContent(cs)
				r.attach(runCtx, memoryTransport{hub: hub})
				return cs
			}
			a, b := replica("replica-a"), replica("replica-b")
			hub.joined.Wait()

			parent, err := a.Insert(ctx, "rdf_parents", map[string]any{"name": "p"})
			require.NoError(t, err)
			child, err := a.Insert(ctx, "rdf_children", map[string]any{"body": "c", "parent": parent.ID.String()})
			require.NoError(t, err)
			// The inserts' own announcement, one message for the window, must
			// reach B before B caches, or it would drop the child and hide
			// what the delete says.
			require.Eventually(t, func() bool { return hub.published() >= 1 }, 5*time.Second, 20*time.Millisecond)

			list, err := b.List(ctx, "rdf_children", 10, 0, nil)
			require.NoError(t, err)
			require.Len(t, list, 1)
			_, err = b.GetByID(ctx, "rdf_children", child.ID)
			require.NoError(t, err)

			require.NoError(t, a.Delete(ctx, "rdf_parents", parent.ID))

			require.Eventually(t, func() bool {
				list, err := b.List(ctx, "rdf_children", 10, 0, nil)
				if err != nil || len(list) != 0 {
					return false
				}
				_, err = b.GetByID(ctx, "rdf_children", child.ID)
				return errors.Is(err, domain.ErrNotFound)
			}, 5*time.Second, 50*time.Millisecond, "replica B still serves the child the delete removed")
		})
	}
}
