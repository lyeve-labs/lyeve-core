package runtime

import (
	"bytes"
	"context"
	"errors"
	"log"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/internal/testhost"
	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

func TestErasure_ARepeatAfterASharedAddressWarns_Postgres(t *testing.T) {
	testErasureRepeatAfterASharedAddress(t, testdb.Postgres(t))
}

func TestErasure_ARepeatAfterASharedAddressWarns_MySQL(t *testing.T) {
	testErasureRepeatAfterASharedAddress(t, testdb.MySQL(t))
}

func TestErasure_ARepeatAfterASharedAddressWarns_MSSQL(t *testing.T) {
	testErasureRepeatAfterASharedAddress(t, testdb.MSSQL(t))
}

// A run that keeps rows under an address another account holds still erases
// the account, address included. A repeated request by the account's id then
// finds nothing to report, so the answer says what it cannot tell.
func testErasureRepeatAfterASharedAddress(t *testing.T, pool db.DB) {
	t.Helper()
	ctx := context.Background()
	eraserOnly(t, pool)

	tag := uuid.NewString()[:8]
	shared := norm.NFC.String("jos\u00e9-" + tag + "@example.com")
	subject, other := uuid.New(), uuid.New()
	for id, provider := range map[uuid.UUID]string{subject: shared, other: norm.NFD.String(shared)} {
		_, err := pool.Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, provider_email, tenant_id) VALUES ($1, $2, 'x', $3, 'acme')`,
			id, id.String()[:8]+"-"+tag+"@example.com", provider)
		require.NoError(t, err)
	}

	res, err := compliance.RunSubjectErasureWithHolds(ctx, subject.String())
	require.NoError(t, err)
	assert.Equal(t, 1, res.Shared)
	assert.Empty(t, res.Warnings, "the first answer reports the shared address itself")

	res, err = compliance.RunSubjectErasureWithHolds(ctx, subject.String())
	require.NoError(t, err)
	assert.Zero(t, res.Shared)
	assert.Zero(t, res.Rows)
	assert.Equal(t, []string{erasedBeforeWarning}, res.Warnings)

	res, err = compliance.RunSubjectErasureWithHolds(ctx, uuid.NewString())
	require.NoError(t, err)
	assert.Empty(t, res.Warnings, "an id that names no erased account")
}

func TestErasure_ARepeatByAddressWarns_Postgres(t *testing.T) {
	testErasureRepeatByAddress(t, testdb.Postgres(t))
}

func TestErasure_ARepeatByAddressWarns_MySQL(t *testing.T) {
	testErasureRepeatByAddress(t, testdb.MySQL(t))
}

func TestErasure_ARepeatByAddressWarns_MSSQL(t *testing.T) {
	testErasureRepeatByAddress(t, testdb.MSSQL(t))
}

// An erased account no longer holds its address, so a request that repeats the
// address names nobody. It cannot be told from an address no account ever
// held, and both answers say so.
func testErasureRepeatByAddress(t *testing.T, pool db.DB) {
	t.Helper()
	ctx := context.Background()
	eraserOnly(t, pool)

	tag := uuid.NewString()[:8]
	own, shared := "own-"+tag+"@example.com", "shared-"+tag+"@example.com"
	_, err := pool.Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, provider_email, tenant_id) VALUES ($1, $2, 'x', $3, 'acme')`,
		uuid.New(), own, shared)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, tenant_id) VALUES ($1, $2, 'x', 'acme')`, uuid.New(), shared)
	require.NoError(t, err)

	res, err := compliance.RunSubjectErasureWithHolds(ctx, own)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Shared)
	assert.Empty(t, res.Warnings, "the first answer reports the shared address itself")

	for _, address := range []string{own, "nobody-" + tag + "@example.com"} {
		logged := captureLog(t)
		res, err = compliance.RunSubjectErasureWithHolds(ctx, address)
		require.NoError(t, err)
		assert.Contains(t, logged.String(), "no account is registered under the address")
		assert.Contains(t, logged.String(), compliance.SubjectRef(address))
		assert.NotContains(t, logged.String(), address)
		assert.Zero(t, res.Shared)
		assert.Zero(t, res.Rows)
		assert.Equal(t, []string{noAccountWarning}, res.Warnings)
	}
}

func TestErasure_ARepeatAfterAnUnfinishedRunWarns_Postgres(t *testing.T) {
	testErasureRepeatAfterAnUnfinishedRun(t, testdb.Postgres(t))
}

func TestErasure_ARepeatAfterAnUnfinishedRunWarns_MySQL(t *testing.T) {
	testErasureRepeatAfterAnUnfinishedRun(t, testdb.MySQL(t))
}

func TestErasure_ARepeatAfterAnUnfinishedRunWarns_MSSQL(t *testing.T) {
	testErasureRepeatAfterAnUnfinishedRun(t, testdb.MSSQL(t))
}

// The first run reports an address another account holds too. The plugin that
// keeps it beside the account erases it, and a later eraser fails. The run that
// finishes the erasure no longer sees the address, so it says that one came
// before it.
func testErasureRepeatAfterAnUnfinishedRun(t *testing.T, pool db.DB) {
	t.Helper()
	ctx := context.Background()
	eraserOnly(t, pool)

	tag := uuid.NewString()[:8]
	shared := "shared-" + tag + "@example.com"
	subject, other := uuid.New(), uuid.New()
	for id, email := range map[uuid.UUID]string{subject: "own-" + tag + "@example.com", other: shared} {
		_, err := pool.Exec(ctx, `INSERT INTO sys_users (id, email, password_hash, tenant_id) VALUES ($1, $2, 'x', 'acme')`, id, email)
		require.NoError(t, err)
	}
	linked, away := []string{shared}, errors.New("another store is away")
	host := testhost.New(pool)
	compliance.RegisterSubjectEraser(compliance.NewDeclaredEraser("links", host, compliance.SubjectErasure{
		Tables: []string{"sys_users"},
		Final:  true,
		Addresses: func(_ context.Context, _ core.Host, accountID string) ([]string, error) {
			if accountID != subject.String() {
				return nil, nil
			}
			return linked, nil
		},
		Erase: func(context.Context, core.Host, string) (int64, error) {
			linked = nil
			return 1, nil
		},
	}))
	compliance.RegisterSubjectEraser(compliance.NewDeclaredEraser("records", host, compliance.SubjectErasure{
		Tables:    []string{"sys_users"},
		Final:     true,
		Addresses: func(context.Context, core.Host, string) ([]string, error) { return nil, nil },
		Erase:     func(context.Context, core.Host, string) (int64, error) { return 0, away },
	}))

	res, err := compliance.RunSubjectErasureWithHolds(ctx, subject.String())
	require.Error(t, err)
	assert.Equal(t, 1, res.Shared)
	assert.Empty(t, res.Warnings, "no run came before the first")

	away = nil
	logged := captureLog(t)
	res, err = compliance.RunSubjectErasureWithHolds(ctx, subject.String())
	require.NoError(t, err)
	assert.Zero(t, res.Shared)
	assert.Equal(t, []string{unfinishedBeforeWarning}, res.Warnings)
	assert.Contains(t, logged.String(), "an earlier run did not finish")
}

// eraserOnly leaves the account eraser over pool as the only one registered.
func eraserOnly(t *testing.T, pool db.DB) {
	t.Helper()
	compliance.ResetHoldChecker()
	t.Cleanup(compliance.ResetHoldChecker)
	compliance.ResetSubjectErasers()
	t.Cleanup(compliance.ResetSubjectErasers)
	compliance.RegisterSubjectEraser(newSysUserEraser(testhost.New(pool)))
}

// captureLog collects what is logged from here to the end of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev, out, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
	})
	return &buf
}
