//go:build !mutest

package db_test

import (
	"context"
	"database/sql"
	"errors"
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

// afterWriteDB runs wrote once an INSERT or an UPDATE of table has completed,
// and answers the next read of the table with the error wrote returned. The
// store's own repair of a table it meets first is neither.
type afterWriteDB struct {
	db.DB
	table   string
	wrote   func() error
	written bool
	refuse  error
}

func (d *afterWriteDB) Exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	res, err := d.DB.Exec(ctx, q, args...)
	stmt := strings.TrimSpace(q)
	if err == nil && (strings.HasPrefix(stmt, "INSERT INTO "+d.table) || strings.HasPrefix(stmt, "UPDATE "+d.table)) {
		d.written = true
		d.refuse = d.wrote()
	}
	return res, err
}

func (d *afterWriteDB) QueryRow(ctx context.Context, q string, args ...any) (*sql.Row, error) {
	if d.refuse != nil && strings.Contains(q, d.table) {
		return nil, d.refuse
	}
	return d.DB.QueryRow(ctx, q, args...)
}

// MySQL and SQL Server return no row from an INSERT or an UPDATE, so the store
// reads it back with a second statement. A caller told that the write failed
// sends it again, so a write whose read fails must not stay stored: a create
// would leave a second entry.
func TestContentStore_AWriteThatIsNotReadBackIsNotStored(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		if pool.Engine() == "postgres" {
			t.Skip("PostgreSQL returns the row from the statement that writes it")
		}
		ctx := context.Background()
		schemas := newTestRegistry(t, pool)
		require.NoError(t, schemas.Upsert(ctx, &domain.Schema{
			Name:          "readback_probe",
			WithCreatedAt: true,
			WithUpdatedAt: true,
			Fields:        []domain.SchemaField{{Name: "title", FieldType: "text"}},
		}))
		table := domain.TableName("readback_probe")
		existing, err := db.NewContentStore(pool, schemas.Source()).Insert(ctx, "readback_probe", map[string]any{"title": "before"})
		require.NoError(t, err)

		writes := map[string]func(ctx context.Context, store *db.ContentStore, data map[string]any) error{
			"create": func(ctx context.Context, store *db.ContentStore, data map[string]any) error {
				_, err := store.Insert(ctx, "readback_probe", data)
				return err
			},
			"create under an id": func(ctx context.Context, store *db.ContentStore, data map[string]any) error {
				_, err := store.InsertWithID(ctx, "readback_probe", uuid.New(), data)
				return err
			},
			"update": func(ctx context.Context, store *db.ContentStore, data map[string]any) error {
				_, err := store.Update(ctx, "readback_probe", existing.ID, data, time.Time{})
				return err
			},
		}
		for name, write := range writes {
			for cause, refuse := range map[string]error{
				"the client leaves":   nil,
				"the read is refused": errors.New("no connection for the read"),
			} {
				t.Run(name+"/"+cause, func(t *testing.T) {
					reqCtx, cancel := context.WithCancel(ctx)
					defer cancel()
					failing := &afterWriteDB{DB: pool, table: table, wrote: func() error {
						if refuse == nil {
							cancel()
						}
						return refuse
					}}

					title := name + ", " + cause
					err := write(reqCtx, db.NewContentStore(failing, schemas.Source()), map[string]any{"title": title})
					require.True(t, failing.written, "the statement that writes never ran")
					require.Error(t, err)

					row, err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE title = $1`, table), title)
					require.NoError(t, err)
					var stored int
					require.NoError(t, row.Scan(&stored))
					assert.Zero(t, stored, "a write answered as failed was stored")
				})
			}
		}
	})
}
