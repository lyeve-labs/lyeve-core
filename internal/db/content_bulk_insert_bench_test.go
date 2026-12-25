package db_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// BenchmarkContentStore_BulkInsert measures one batch of 1, 100 and 500 rows
// on each dialect the run enables, the sizes a bulk create sends.
func BenchmarkContentStore_BulkInsert(b *testing.B) {
	for _, dialect := range []string{"postgres", "mysql", "mssql"} {
		b.Run(dialect, func(b *testing.B) {
			if !testdb.ShouldTest(dialect) {
				b.Skipf("CI_DIALECT != %s", dialect)
			}
			ctx := context.Background()
			precision, scale := 10, 2
			pool := testdb.Open(b, dialect)
			schemas := newTestRegistry(b, pool)
			if err := schemas.Upsert(ctx, &domain.Schema{
				Name: "bulk_bench",
				Fields: []domain.SchemaField{
					{Name: "title", FieldType: "text"},
					{Name: "body", FieldType: "text"},
					{Name: "rank", FieldType: "integer"},
					{Name: "price", FieldType: "decimal", Precision: &precision, Scale: &scale},
					{Name: "live", FieldType: "boolean"},
					{Name: "at", FieldType: "datetime"},
				},
			}); err != nil {
				b.Fatal(err)
			}
			store := db.NewContentStore(pool, schemas.Source())
			for _, n := range []int{1, 100, 500} {
				items := make([]map[string]any, n)
				for i := range items {
					items[i] = map[string]any{
						"title": fmt.Sprintf("entry %d", i),
						"body":  fmt.Sprintf("body of entry %d", i),
						"rank":  i,
						"price": "12.50",
						"live":  i%2 == 0,
						"at":    "2026-12-25T06:00:00Z",
					}
				}
				b.Run(fmt.Sprintf("rows=%d", n), func(b *testing.B) {
					for b.Loop() {
						if _, err := store.BulkInsert(ctx, "bulk_bench", items); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}
