//go:build !mutest

package db_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
)

// storedNumber is the text of what the price column holds for id, without the
// zeros that end its fraction, and "null" for none. An answer read through
// the API would hide a wrong digit, because it goes through a float64.
func storedNumber(t *testing.T, pool db.DB, id uuid.UUID) string {
	t.Helper()
	text := map[string]string{
		"postgres": "price::text", "mysql": "CAST(price AS CHAR)", "mssql": "CONVERT(varchar(60), price)",
	}[pool.Engine()]
	row, err := pool.QueryRow(context.Background(),
		fmt.Sprintf(`SELECT COALESCE(%s, 'null') FROM %s WHERE id = $1`, text, domain.TableName("priced")), id)
	require.NoError(t, err)
	var got string
	require.NoError(t, row.Scan(&got))
	if strings.Contains(got, ".") {
		got = strings.TrimRight(strings.TrimRight(got, "0"), ".")
	}
	return got
}

func pricedStore(t *testing.T, pool db.DB) *db.ContentStore {
	t.Helper()
	schemas := newTestRegistry(t, pool)
	require.NoError(t, schemas.Upsert(context.Background(), &domain.Schema{
		Name:   "priced",
		Fields: []domain.SchemaField{{Name: "price", FieldType: "number", Unique: true}, {Name: "title", FieldType: "text"}},
	}))
	return db.NewContentStore(pool, schemas.Source())
}

// SQL Server turns a float64 into the decimal of its binary value, so
// 123456789.123 was kept as 123456789.1229999959.
func TestContentStore_KeepsANumberAsSent(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		store := pricedStore(t, pool)
		numbers := []struct {
			sent any
			want string
		}{
			{123456789.123, "123456789.123"},
			{-98765432.1, "-98765432.1"},
			{0.1, "0.1"},
			{float64(42), "42"},
			{7, "7"},
			{1e22, "10000000000000000000000"},
			{0.0000000001, "0.0000000001"},
			{" 5.50 ", "5.5"},
			{nil, "null"},
			{float64(0), "0"},
		}
		items := make([]map[string]any, len(numbers))
		for i, n := range numbers {
			items[i] = map[string]any{"price": n.sent, "title": "bulk"}
		}

		rows, err := store.BulkInsert(ctx, "priced", items)
		require.NoError(t, err)
		for i, n := range numbers {
			assert.Equal(t, n.want, storedNumber(t, pool, rows[i].ID), "bulk create of %v", n.sent)
		}
		_, err = store.Insert(ctx, "priced", map[string]any{"price": "123456789.123"})
		require.Error(t, err, "the same number in its other form is a duplicate")
		found, err := store.List(ctx, "priced", 10, 0, map[string]any{"price": "123456789.123"})
		require.NoError(t, err)
		assert.Len(t, found, 1, "a filter for the exact number finds the entry")
		for _, row := range rows {
			require.NoError(t, store.Delete(ctx, "priced", row.ID))
		}

		for _, n := range numbers {
			created, err := store.Insert(ctx, "priced", map[string]any{"price": n.sent})
			require.NoError(t, err)
			assert.Equal(t, n.want, storedNumber(t, pool, created.ID), "create of %v", n.sent)
			require.NoError(t, store.Delete(ctx, "priced", created.ID))

			other, err := store.Insert(ctx, "priced", map[string]any{"price": 1.5})
			require.NoError(t, err)
			_, err = store.Update(ctx, "priced", other.ID, map[string]any{"price": n.sent}, time.Time{})
			require.NoError(t, err)
			assert.Equal(t, n.want, storedNumber(t, pool, other.ID), "update to %v", n.sent)
			require.NoError(t, store.Delete(ctx, "priced", other.ID))
		}
	})
}

// A number column keeps ten digits behind the point on MySQL and SQL Server.
// What is smaller is a plain zero there, never one with a sign, which a
// unique field would take for a second value.
func TestContentStore_RoundsANumberPastItsColumn(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		if pool.Engine() == "postgres" {
			t.Skip("PostgreSQL keeps every digit")
		}
		ctx := context.Background()
		store := pricedStore(t, pool)
		for sent, want := range map[float64]string{
			0.12345678905:   "0.1234567891",
			-0.000000000001: "0",
			0.00000000005:   "0.0000000001",
		} {
			rows, err := store.BulkInsert(ctx, "priced", []map[string]any{{"price": sent}, {"price": nil}})
			require.NoError(t, err)
			assert.Equal(t, want, storedNumber(t, pool, rows[0].ID), "bulk create of %v", sent)
			require.NoError(t, store.Delete(ctx, "priced", rows[0].ID))
			created, err := store.Insert(ctx, "priced", map[string]any{"price": sent})
			require.NoError(t, err)
			assert.Equal(t, want, storedNumber(t, pool, created.ID), "create of %v", sent)
			require.NoError(t, store.Delete(ctx, "priced", created.ID))
		}
	})
}

// Text that is no number is refused on every database, in a batch too, where
// SQL Server binds a null as an empty text.
func TestContentStore_RefusesTextThatIsNoNumber(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		store := pricedStore(t, pool)
		for _, sent := range []string{"", " ", "null", "five"} {
			_, err := store.Insert(ctx, "priced", map[string]any{"price": sent})
			assert.Error(t, err, "create of %q", sent)
			_, err = store.BulkInsert(ctx, "priced", []map[string]any{{"price": 1.0}, {"price": sent}})
			assert.Error(t, err, "bulk create of %q", sent)
		}
	})
}
