//go:build !mutest

package db_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
)

// refusesUnreadWrite runs write alone and inside a serialized write, against a
// store that cannot read the account back after writing it: once because the
// client left and once because the read is refused. Each time the accounts must
// be what they were before.
func refusesUnreadWrite(t *testing.T, pool db.DB, write func(ctx context.Context, users *db.UserStore) error) {
	t.Helper()
	t.Run("alone", func(t *testing.T) { refusesUnreadWriteAs(t, pool, write) })
	t.Run("inside a serialized write", func(t *testing.T) {
		refusesUnreadWriteAs(t, pool, func(ctx context.Context, users *db.UserStore) error {
			return db.SerializeWrite(ctx, pool, "readback_probe", func(ctx context.Context) error {
				return write(ctx, users)
			})
		})
	})
}

func refusesUnreadWriteAs(t *testing.T, pool db.DB, write func(ctx context.Context, users *db.UserStore) error) {
	t.Helper()
	ctx := context.Background()
	for cause, refuse := range map[string]error{
		"the client leaves":   nil,
		"the read is refused": errors.New("no connection for the read"),
	} {
		t.Run(cause, func(t *testing.T) {
			before, err := db.NewUserStore(pool).ListMatching(ctx, "", "", 100, 0)
			require.NoError(t, err)

			reqCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			failing := &afterWriteDB{DB: pool, table: "sys_users", wrote: func() error {
				if refuse == nil {
					cancel()
				}
				return refuse
			}}
			err = write(reqCtx, db.NewUserStore(failing))
			require.True(t, failing.written, "the statement that writes never ran")
			require.Error(t, err)
			assert.NotErrorIs(t, err, domain.ErrConflict, "a read that failed is not a taken address")

			after, err := db.NewUserStore(pool).ListMatching(ctx, "", "", 100, 0)
			require.NoError(t, err)
			assert.Equal(t, before, after, "a write answered as failed was stored")
		})
	}
}

// The store writes an account and reads it back with a second statement. A
// caller told that the write failed sends it again, so a write whose read
// fails must not stay stored: a second create would answer that the address is
// taken.
func TestUserStore_AWriteThatIsNotReadBackIsNotStored(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		existing, err := db.NewUserStore(pool).Create(ctx, "before@example.test", "hash", []string{"editor"}, "acme")
		require.NoError(t, err)

		disabled := true
		for name, write := range map[string]func(ctx context.Context, users *db.UserStore) error{
			"create": func(ctx context.Context, users *db.UserStore) error {
				_, err := users.Create(ctx, "new@example.test", "hash", []string{"editor"}, "acme")
				return err
			},
			"create tenant-local": func(ctx context.Context, users *db.UserStore) error {
				_, _, err := users.CreateTenantLocal(ctx, "acme", "local@example.test", "hash", nil, true)
				return err
			},
			"create for a trusted issuer": func(ctx context.Context, users *db.UserStore) error {
				_, err := users.EnsureExternalUser(ctx, uuid.New(), "issuer@example.test", "!EXTERNAL_ISSUER!", []string{"editor"}, "acme")
				return err
			},
			"update roles": func(ctx context.Context, users *db.UserStore) error {
				_, err := users.UpdateRoles(ctx, existing.ID, []string{"viewer"})
				return err
			},
			"set account state": func(ctx context.Context, users *db.UserStore) error {
				_, err := users.SetAccountState(ctx, existing.ID, &disabled, nil)
				return err
			},
			"set password": func(ctx context.Context, users *db.UserStore) error {
				_, err := users.SetPassword(ctx, existing.ID, "another hash")
				return err
			},
		} {
			t.Run(name, func(t *testing.T) { refusesUnreadWrite(t, pool, write) })
		}
	})
}

// A first admin that is stored but answered as failed closes the setup to the
// person who was told to try again.
func TestCreateFirstAdmin_AnAdminThatIsNotReadBackIsNotStored(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		refusesUnreadWrite(t, pool, func(ctx context.Context, users *db.UserStore) error {
			_, err := users.CreateFirstAdmin(ctx, "owner@example.test", "hash", "default")
			return err
		})
	})
}

// A caller may go on after a create it was refused and commit the rest. The
// create's savepoint takes its account back alone.
func TestUserStore_ACreateThatIsNotReadBackIsUndoneInAWriteThatGoesOn(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		for name, create := range map[string]func(ctx context.Context, users *db.UserStore) error{
			"tenant-local": func(ctx context.Context, users *db.UserStore) error {
				_, _, err := users.CreateTenantLocal(ctx, "acme", "local@example.test", "hash", nil, true)
				return err
			},
			"trusted issuer": func(ctx context.Context, users *db.UserStore) error {
				_, err := users.EnsureExternalUser(ctx, uuid.New(), "issuer@example.test", "!EXTERNAL_ISSUER!", []string{"editor"}, "acme")
				return err
			},
		} {
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				failing := &afterWriteDB{DB: pool, table: "sys_users", wrote: func() error {
					return errors.New("no connection for the read")
				}}
				tenant := "after-" + uuid.NewString()[:8]
				require.NoError(t, db.WriteInTransaction(ctx, pool, func(ctx context.Context) error {
					require.Error(t, create(ctx, db.NewUserStore(failing)))
					_, err := db.NewUserStore(pool).Create(ctx, tenant+"@example.test", "hash", []string{"editor"}, tenant)
					return err
				}))
				require.True(t, failing.written, "the statement that writes never ran")

				stored, err := db.NewUserStore(pool).ListMatching(ctx, "", "", 100, 0)
				require.NoError(t, err)
				tenants := make([]string, 0, len(stored))
				for _, u := range stored {
					tenants = append(tenants, u.TenantID)
				}
				assert.Contains(t, tenants, tenant, "the rest of the write is stored")
				assert.NotContains(t, tenants, "acme", "the refused account was stored")
			})
		}
	})
}
