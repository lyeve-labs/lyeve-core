package runtime

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/internal/testhost"
	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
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
	compliance.ResetHoldChecker()
	t.Cleanup(compliance.ResetHoldChecker)
	compliance.ResetSubjectErasers()
	t.Cleanup(compliance.ResetSubjectErasers)
	compliance.RegisterSubjectEraser(newSysUserEraser(testhost.New(pool)))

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

	for _, identifier := range []string{uuid.NewString(), "nobody-" + tag + "@example.com"} {
		res, err = compliance.RunSubjectErasureWithHolds(ctx, identifier)
		require.NoError(t, err)
		assert.Empty(t, res.Warnings, "an identifier that names no erased account")
	}
}
