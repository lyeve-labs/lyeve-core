package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/bits"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	mssql "github.com/microsoft/go-mssqldb"
)

// UserStore handles CRUD for sys_users.
type UserStore struct{ pool DB }

// NewUserStore constructs a UserStore backed by the given DB pool.
func NewUserStore(pool DB) *UserStore { return &UserStore{pool: pool} }

// accountAddress returns the form an account stores address in, or an error
// wrapping domain.ErrValidation when it is not one plain address. A display
// name or angle brackets would be stored as part of the address, and no
// sign-in or subject request would ever name it that way.
func accountAddress(address string) (string, error) {
	address = core.NormalizeEmail(address)
	if !core.ValidEmail(address) {
		return "", fmt.Errorf("not an email address: %w", domain.ErrValidation)
	}
	return address, nil
}

// Count returns the total number of users in the database.
func (s *UserStore) Count(ctx context.Context) (int64, error) {
	var n int64
	// lyeve:cross-tenant sys_users first-run setup and the boot's setup token ask whether the install has any account, and only that answer leaves
	row, err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM sys_users`)
	if err != nil {
		return 0, fmt.Errorf("count users: %w", err)
	}
	if err := row.Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// Create inserts a new user and returns it.
// Uses Exec + GetByID instead of RETURNING for cross-dialect portability.
//
// The address is normalized here rather than in the handlers so that the two
// callers that reach this store, admin user creation and first-boot setup,
// cannot disagree about it, and so a third caller added later inherits the
// rule instead of having to remember it.
//
// An address a tenant-local account already holds in the same tenant is
// refused with domain.ErrConflict: the tenant would otherwise hold two
// accounts for one person, and which one a sign-in reached would depend on the
// door.
func (s *UserStore) Create(ctx context.Context, email, passwordHash string, roles []string, tenantID string) (*domain.User, error) {
	email, err := accountAddress(email)
	if err != nil {
		return nil, fmt.Errorf("create user: %w", err)
	}
	if _, err := s.GetByTenantProviderEmail(ctx, tenantID, email); err == nil {
		return nil, fmt.Errorf("create user: a tenant-local account holds the address: %w", domain.ErrConflict)
	} else if !errors.Is(err, domain.ErrNotFound) {
		return nil, fmt.Errorf("create user: %w", err)
	}
	id := uuid.New()
	rolesArg, err := encodeStringArray(s.pool.Engine(), roles)
	if err != nil {
		return nil, fmt.Errorf("create user: encode roles: %w", err)
	}
	u, err := s.writeAccount(ctx, id, func(ctx context.Context) error {
		_, err := s.pool.Exec(ctx, `
			INSERT INTO sys_users (id, email, password_hash, roles, tenant_id)
			VALUES ($1, $2, $3, $4, $5)`,
			id, email, passwordHash, rolesArg, tenantID,
		)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("create user: %w", err)
	}
	return u, nil
}

// writeAccount runs write and reads the account id back, both in one
// transaction. A write whose read fails is taken back, so a caller told that
// it failed can send it again. Inside a serialized write, that write's
// rollback takes it back.
func (s *UserStore) writeAccount(ctx context.Context, id uuid.UUID, write func(ctx context.Context) error) (*domain.User, error) {
	var u *domain.User
	err := WriteInTransaction(ctx, s.pool, func(ctx context.Context) error {
		if err := write(ctx); err != nil {
			return err
		}
		var err error
		u, err = s.GetByID(ctx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return u, nil
}

// ErrSetupComplete is returned by CreateFirstAdmin when an account already
// exists. It wraps domain.ErrConflict so status mapping reads it as a 409.
var ErrSetupComplete = fmt.Errorf("first admin already exists: %w", domain.ErrConflict)

// CreateFirstAdmin creates the bootstrap super_admin, and only while
// sys_users is empty.
//
// A count followed by an insert lets two callers that count together both
// win. So both statements run in one transaction that first updates the
// single row of sys_setup_lock: the row lock is held to commit, a concurrent
// caller waits on it, and the count it then runs sees the committed account
// and refuses with ErrSetupComplete. A locked known row serializes the same
// way on all three dialects and at every isolation level the engine runs.
func (s *UserStore) CreateFirstAdmin(ctx context.Context, email, passwordHash, tenantID string) (*domain.User, error) {
	email, err := accountAddress(email)
	if err != nil {
		return nil, fmt.Errorf("create first admin: %w", err)
	}
	rolesArg, err := encodeStringArray(s.pool.Engine(), []string{"super_admin"})
	if err != nil {
		return nil, fmt.Errorf("create first admin: encode roles: %w", err)
	}
	id := uuid.New()
	u, err := s.writeAccount(ctx, id, func(ctx context.Context) error {
		res, err := s.pool.Exec(ctx, `UPDATE sys_setup_lock SET claimed_at = $1 WHERE id = 1`, time.Now().UTC())
		if err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			// The migration seeds the row. One missing means it was deleted by
			// hand. Recreating it inside this transaction still serializes: a
			// concurrent caller's insert collides on the primary key.
			if _, err := s.pool.Exec(ctx, `INSERT INTO sys_setup_lock (id, claimed_at) VALUES (1, $1)`, time.Now().UTC()); err != nil {
				return fmt.Errorf("lock: %w", err)
			}
		}

		count, err := s.Count(ctx)
		if err != nil {
			return err
		}
		if count > 0 {
			return ErrSetupComplete
		}

		if _, err := s.pool.Exec(ctx, `
			INSERT INTO sys_users (id, email, password_hash, roles, tenant_id)
			VALUES ($1, $2, $3, $4, $5)`,
			id, email, passwordHash, rolesArg, tenantID,
		); err != nil {
			return fmt.Errorf("insert: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("create first admin: %w", err)
	}
	return u, nil
}

// GetByEmail fetches a user by email. Returns domain.ErrNotFound if missing.
//
// The argument is normalized with the same function Create uses, so the login
// path resolves exactly the row the create path wrote. The predicate stays a
// plain equality: wrapping the column in LOWER() would make the unique index
// on email unusable and turn every login into a table scan.
func (s *UserStore) GetByEmail(ctx context.Context, email string) (*domain.User, error) {
	email = core.NormalizeEmail(email)
	u, err := s.getOne(ctx, "get user by email", `WHERE email = $1`, email)
	if err != nil {
		return nil, err
	}
	return holderOf(u, u.Email, email)
}

// holderOf returns u when stored, the address column a lookup compared, is
// address under compliance.SameAddress, and domain.ErrNotFound otherwise.
// Equality in SQL follows the column's collation, which is not the address
// rule on every dialect, so the stored value is compared again and an
// address resolves to the same account, or to none, on all three.
func holderOf(u *domain.User, stored, address string) (*domain.User, error) {
	if !compliance.SameAddress(stored, address) {
		return nil, domain.ErrNotFound
	}
	return u, nil
}

// GetByID fetches a user by UUID. Returns domain.ErrNotFound if missing.
func (s *UserStore) GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error) {
	return s.getOne(ctx, "get user by id", `WHERE id = $1`, id)
}

// userColumns is every column a domain.User carries, in the order scanUser
// reads them.
const userColumns = `id, email, password_hash, roles, tenant_id, token_version, disabled, expires_at, created_at, updated_at, provider_email, provider_seen_at`

// rowScanner is a *sql.Row or *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanUser reads one row selected with userColumns.
func scanUser(engine string, row rowScanner, u *domain.User) error {
	var providerEmail sql.NullString
	if err := row.Scan(scanUUID(engine, &u.ID), &u.Email, &u.PasswordHash, newRolesScanner(&u.Roles),
		&u.TenantID, &u.TokenVersion, &u.Disabled, &u.ExpiresAt, &u.CreatedAt, &u.UpdatedAt,
		&providerEmail, &u.ProviderSeenAt); err != nil {
		return err
	}
	u.ProviderEmail = providerEmail.String
	if u.ProviderSeenAt != nil {
		seen := u.ProviderSeenAt.UTC()
		u.ProviderSeenAt = &seen
	}
	return nil
}

// getOne reads the single row the where clause names. op prefixes the error.
func (s *UserStore) getOne(ctx context.Context, op, where string, args ...any) (*domain.User, error) {
	// lyeve:cross-tenant sys_users the caller supplies the where clause, and
	// each caller vouches for the id it passes: the caller's own verified token
	// or flow, a super admin route, or a builder connection's approver or a data
	// export schedule's owner, whose roles TenantRoles returns only after the
	// membership check. The passkey revocation fallback reads the account only
	// for the tenant its log line is filed under. The sign-in email is unique
	// per install, and the tenant readers pass tenant_id themselves.
	row, err := s.pool.QueryRow(ctx, `SELECT `+userColumns+` FROM sys_users `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	var u domain.User
	if err := scanUser(s.pool.Engine(), row, &u); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return &u, nil
}

// GetByTenantProviderEmail fetches the account in tenantID whose
// provider_email is address. Returns domain.ErrNotFound if missing. The unique
// index on (tenant_id, provider_email) serves it.
func (s *UserStore) GetByTenantProviderEmail(ctx context.Context, tenantID, address string) (*domain.User, error) {
	address = core.NormalizeEmail(address)
	u, err := s.getOne(ctx, "get user by tenant and provider email",
		`WHERE tenant_id = $1 AND provider_email = $2`, tenantID, address)
	if err != nil {
		return nil, err
	}
	return holderOf(u, u.ProviderEmail, address)
}

// GetByTenantAddress fetches the account in tenantID whose email or
// provider_email is address. Returns domain.ErrNotFound if missing.
//
// It reads the tenant-local account first and the tenant's own email account
// second, and both reads run whatever the first finds, so a tenant-local
// account wins and the work done does not depend on which rows exist.
func (s *UserStore) GetByTenantAddress(ctx context.Context, tenantID, address string) (*domain.User, error) {
	address = core.NormalizeEmail(address)
	local, localErr := s.GetByTenantProviderEmail(ctx, tenantID, address)
	own, ownErr := s.getOne(ctx, "get user by tenant and email",
		`WHERE tenant_id = $1 AND email = $2`, tenantID, address)
	if ownErr == nil {
		own, ownErr = holderOf(own, own.Email, address)
	}
	switch {
	case localErr == nil:
		return local, nil
	case !errors.Is(localErr, domain.ErrNotFound):
		return nil, localErr
	case ownErr == nil:
		return own, nil
	default:
		return nil, ownErr
	}
}

// CreateTenantLocal inserts an account that belongs to tenantID alone: its
// email is core.TenantLocalEmail of its id and provider_email holds address.
// seen stamps provider_seen_at with the creation time. A nil roles takes
// editor, the role a provider sign-up has always been given. An empty
// non-nil roles is stored as no roles.
//
// Two first sign-ins at the same moment both insert. The unique index on
// (tenant_id, provider_email) fails the second, which then reads the winner
// back and returns it with created false. The savepoint keeps a serialized
// write's transaction usable for that read on Postgres.
func (s *UserStore) CreateTenantLocal(ctx context.Context, tenantID, address, passwordHash string, roles []string, seen bool) (u *domain.User, created bool, err error) {
	address, err = accountAddress(address)
	if err != nil {
		return nil, false, fmt.Errorf("create tenant-local user: %w", err)
	}
	if roles == nil {
		roles = []string{"editor"}
	}
	rolesArg, err := encodeStringArray(s.pool.Engine(), roles)
	if err != nil {
		return nil, false, fmt.Errorf("create tenant-local user: encode roles: %w", err)
	}
	id := uuid.New()
	var seenAt *time.Time
	if seen {
		now := time.Now().UTC()
		seenAt = &now
	}
	insertErr := savepoint(ctx, s.pool.Engine(), "create_tenant_local_user", func() error {
		var err error
		u, err = s.writeAccount(ctx, id, func(ctx context.Context) error {
			_, err := s.pool.Exec(ctx, `
				INSERT INTO sys_users (id, email, password_hash, roles, tenant_id, provider_email, provider_seen_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				id, core.TenantLocalEmail(id), passwordHash, rolesArg, tenantID, address, seenAt,
			)
			return err
		})
		return err
	})
	if insertErr != nil {
		// Only a taken key means another create won. Any other failure is
		// the database's, and a caller answers it as unavailable.
		if !core.IsDuplicateKey(insertErr) {
			return nil, false, fmt.Errorf("create tenant-local user: %w", insertErr)
		}
		winner, getErr := s.GetByTenantProviderEmail(ctx, tenantID, address)
		if getErr == nil {
			return winner, false, nil
		}
		return nil, false, fmt.Errorf("create tenant-local user: %w: %w", domain.ErrConflict, insertErr)
	}
	return u, true, nil
}

// StampProviderSeen sets provider_seen_at to now on the account id in
// tenantID. Returns domain.ErrNotFound when the tenant holds no such account.
func (s *UserStore) StampProviderSeen(ctx context.Context, tenantID string, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE sys_users SET provider_seen_at = $1 WHERE id = $2 AND tenant_id = $3`,
		time.Now().UTC(), id, tenantID)
	if err != nil {
		return fmt.Errorf("stamp provider seen: %w", err)
	}
	if n, _ := tag.RowsAffected(); n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// scanUserList scans sql.Rows into a User slice.
func scanUserList(engine string, rows *sql.Rows) ([]*domain.User, error) {
	defer rows.Close()

	var users []*domain.User
	for rows.Next() {
		var u domain.User
		if err := scanUser(engine, rows, &u); err != nil {
			return nil, fmt.Errorf("scan user: %w", err)
		}
		users = append(users, &u)
	}
	return users, rows.Err()
}

// ListMatching returns a page of the accounts whose address contains q and
// that hold role, ordered by created_at ascending, then by id. The address is
// the one SignInEmail answers, so the key a tenant-local account stores as its
// email matches nothing. An empty q or role narrows nothing. Postgres stamps
// every row of one transaction with the same created_at, and offset pages over
// tied rows can repeat some and skip others, so the unique id breaks the tie.
// limit caps the result set. Offset controls the starting position. Both are
// mandatory: callers must supply explicit bounds.
func (s *UserStore) ListMatching(ctx context.Context, q, role string, limit, offset int) ([]*domain.User, error) {
	engine := s.pool.Engine()
	args := []any{limit, offset}
	var conds []string
	if q != "" {
		// Every stored address went through core.NormalizeEmail, and the
		// column compares as bytes on some dialects, so the needle goes
		// through it too or a capital or a decomposed accent finds nothing.
		args = append(args, core.ILikeValue(engine, core.NormalizeEmail(q)))
		ph := fmt.Sprintf("$%d", len(args))
		conds = append(conds, core.ILike(engine, "COALESCE(provider_email, email)", ph)+core.ILikeEscapeClause(engine))
	}
	if role != "" {
		args = append(args, role)
		ph := fmt.Sprintf("$%d", len(args))
		switch engine {
		case "mysql":
			conds = append(conds, "JSON_CONTAINS(roles, JSON_QUOTE("+ph+"))")
		case "mssql":
			// roles takes the database's default collation, which ignores
			// case, and every role check in the engine compares exactly.
			conds = append(conds, "EXISTS (SELECT 1 FROM OPENJSON(roles) WHERE value COLLATE Latin1_General_100_BIN2 = "+ph+")")
		default:
			conds = append(conds, ph+" = ANY(roles)")
		}
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	// lyeve:cross-tenant sys_users the install-wide account list behind GET /api/admin/users, which requires super_admin
	var query string
	if engine == "mssql" {
		query = `SELECT ` + userColumns + `
		FROM sys_users` + where + ` ORDER BY created_at ASC, id ASC OFFSET $2 ROWS FETCH NEXT $1 ROWS ONLY`
	} else {
		query = `SELECT ` + userColumns + `
		FROM sys_users` + where + ` ORDER BY created_at ASC, id ASC LIMIT $1 OFFSET $2`
	}
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	return scanUserList(engine, rows)
}

// UpdateRoles changes the roles of a user.
// Uses Exec + GetByID instead of RETURNING for cross-dialect portability.
//
// A change bumps token_version in the same statement, so a session that
// carries the old roles ends with the change rather than when its token
// expires. Roles the account already holds are not written, and its sessions
// stay. sessions_revoked_at is left alone: it refuses every trusted issuer
// token minted before it, and one of those is what brings the new roles.
func (s *UserStore) UpdateRoles(ctx context.Context, id uuid.UUID, roles []string) (*domain.User, error) {
	current, err := s.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if sameRoles(current.Roles, roles) {
		return current, nil
	}
	return s.changeRoles(ctx, id, roles)
}

// changeRoles is UpdateRoles for a caller that has read the account and knows
// roles differ from the ones it holds.
func (s *UserStore) changeRoles(ctx context.Context, id uuid.UUID, roles []string) (*domain.User, error) {
	rolesArg, err := encodeStringArray(s.pool.Engine(), roles)
	if err != nil {
		return nil, fmt.Errorf("update roles: encode roles: %w", err)
	}
	// lyeve:cross-tenant sys_users a super admin route edits any tenant's account, and EnsureExternalUser checks the account's tenant before it calls this
	u, err := s.writeAccount(ctx, id, func(ctx context.Context) error {
		tag, err := s.pool.Exec(ctx, `
			UPDATE sys_users SET roles = $2, token_version = token_version + 1, updated_at = $3
			WHERE id = $1`,
			id, rolesArg, time.Now().UTC(),
		)
		if err != nil {
			return err
		}
		if n, _ := tag.RowsAffected(); n == 0 {
			return domain.ErrNotFound
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("update roles: %w", err)
	}
	return u, nil
}

// ErrErasurePending refuses to enable or delete an account that an erasure
// locked and has not yet anonymized. Enabling it would let the person sign
// back in and write rows behind an eraser that already ran. Deleting it would
// drop the lock with the row, so a new account for the person signs in, and
// the erasure's retry, which runs by the old id, finds no address to erase
// the rest by.
var ErrErasurePending = fmt.Errorf("account erasure pending: %w", domain.ErrConflict)

// SetAccountState updates the account lockout fields on a user.
//
// A nil argument leaves that column untouched, so a caller that sends only
// "disabled" cannot silently clear an expiry it never mentioned. expiresAt
// carries a second level of indirection for the same reason: a nil pointer
// means "not supplied", while a pointer to nil means "clear it".
//
// Disabling bumps token_version in the same statement. The auth path rejects
// a disabled user on login, refresh and session validation, but an access
// token already in a client's hands stays valid until it expires, so without
// the bump a lockout would not take effect for up to the token lifetime.
//
// Enabling an account whose erasure is pending changes nothing and returns
// ErrErasurePending. The condition is part of the UPDATE, so an erasure that
// starts during the call cannot be undone by it.
func (s *UserStore) SetAccountState(ctx context.Context, id uuid.UUID, disabled *bool, expiresAt **time.Time) (*domain.User, error) {
	sets := []string{"updated_at = $2"}
	args := []any{id, time.Now().UTC()}

	if disabled != nil {
		args = append(args, *disabled)
		sets = append(sets, fmt.Sprintf("disabled = $%d", len(args)))
		if *disabled {
			sets = append(sets, "token_version = token_version + 1", "sessions_revoked_at = $2")
		}
	}
	if expiresAt != nil {
		args = append(args, *expiresAt)
		sets = append(sets, fmt.Sprintf("expires_at = $%d", len(args)))
	}
	if len(sets) == 1 {
		return s.GetByID(ctx, id)
	}
	enabling := disabled != nil && !*disabled
	where := ` WHERE id = $1`
	if enabling {
		where += ` AND erasure_pending_at IS NULL`
	}

	// lyeve:cross-tenant sys_users a super admin route disables or expires any tenant's account
	u, err := s.writeAccount(ctx, id, func(ctx context.Context) error {
		tag, err := s.pool.Exec(ctx,
			`UPDATE sys_users SET `+strings.Join(sets, ", ")+where, args...)
		if err != nil {
			return err
		}
		if n, _ := tag.RowsAffected(); n == 0 {
			if !enabling {
				return domain.ErrNotFound
			}
			if _, err := s.GetByID(ctx, id); err != nil {
				return err
			}
			return ErrErasurePending
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("set account state: %w", err)
	}
	return u, nil
}

// Delete removes a user by ID. An account whose erasure is pending is kept,
// and the call returns ErrErasurePending. The condition is part of the
// DELETE, so an erasure that starts during the call keeps its account.
func (s *UserStore) Delete(ctx context.Context, id uuid.UUID) error {
	// lyeve:cross-tenant sys_users a super admin route deletes any tenant's account
	tag, err := s.pool.Exec(ctx, `DELETE FROM sys_users WHERE id = $1 AND erasure_pending_at IS NULL`, id)
	if err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	if n, _ := tag.RowsAffected(); n == 0 {
		if _, err := s.GetByID(ctx, id); err != nil {
			return err
		}
		return ErrErasurePending
	}
	return nil
}

// GetTokenVersion returns the current token_version for a user.
// Returns 0 (the default) if the user is not found: callers should
// treat that as an invalid user.
func (s *UserStore) GetTokenVersion(ctx context.Context, id uuid.UUID) (int, error) {
	var v int
	// lyeve:cross-tenant sys_users by the account id in the caller's own verified token
	row, err := s.pool.QueryRow(ctx, `SELECT token_version FROM sys_users WHERE id = $1`, id)
	if err != nil {
		return 0, fmt.Errorf("get token version: %w", err)
	}
	if err := row.Scan(&v); err != nil {
		if err == sql.ErrNoRows {
			return 0, domain.ErrNotFound
		}
		return 0, fmt.Errorf("get token version: %w", err)
	}
	return v, nil
}

// GetTokenVersions returns the current token_version of each account in ids.
// An account that does not exist is left out, and so is one the read did not
// reach because SQL Server had a lock in the way. Without row versions a read
// there waits for an open write, so one held account would keep the answer from
// all the others. NOWAIT ends the read at the lock instead, and changes nothing
// where row versions are on. Ask GetTokenVersion for an account left out.
func (s *UserStore) GetTokenVersions(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]int, error) {
	versions := make(map[uuid.UUID]int, len(ids))
	if len(ids) == 0 {
		return versions, nil
	}
	// The list is filled up to a power of two with its last id, so the
	// database sees a handful of statements rather than one for every length.
	args := make([]any, 1<<bits.Len(uint(len(ids)-1)))
	marks := make([]string, len(args))
	for i := range args {
		args[i], marks[i] = ids[min(i, len(ids)-1)], "$"+strconv.Itoa(i+1)
	}
	hint := ""
	if s.pool.Engine() == "mssql" {
		hint = " WITH (NOWAIT)"
	}
	// lyeve:cross-tenant sys_users by the account ids in the callers' own verified tokens
	rows, err := s.pool.Query(ctx, `SELECT id, token_version FROM sys_users`+hint+` WHERE id IN (`+strings.Join(marks, ", ")+`)`, args...)
	if isMSSQLLockTimeout(err) {
		return versions, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get token versions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var v int
		if err := rows.Scan(scanUUID(s.pool.Engine(), &id), &v); err != nil {
			return nil, fmt.Errorf("get token versions: %w", err)
		}
		versions[id] = v
	}
	if err := rows.Err(); err != nil && !isMSSQLLockTimeout(err) {
		return nil, fmt.Errorf("get token versions: %w", err)
	}
	return versions, nil
}

// isMSSQLLockTimeout reports whether SQL Server ended a statement because it
// would not wait longer for a lock.
func isMSSQLLockTimeout(err error) bool {
	var msErr mssql.Error
	return errors.As(err, &msErr) && msErr.Number == 1222
}

// SetPassword replaces a user's password hash and bumps token_version in the
// same statement, so the sessions the old password opened end with it. It is
// the only way an existing user's password changes. There is no self-service
// path.
//
// A trusted issuer's account is refused with ErrConflict: its user signs in
// through the issuer only, and a password set here would give them a login
// that outlives the issuer's say over who they are and what they hold.
func (s *UserStore) SetPassword(ctx context.Context, id uuid.UUID, passwordHash string) (*domain.User, error) {
	// lyeve:cross-tenant sys_users a super admin route recovers any tenant's account
	u, err := s.writeAccount(ctx, id, func(ctx context.Context) error {
		tag, err := s.pool.Exec(ctx,
			`UPDATE sys_users SET password_hash = $2, token_version = token_version + 1, updated_at = $3, sessions_revoked_at = $3 WHERE id = $1 AND password_hash <> $4`,
			id, passwordHash, time.Now().UTC(), auth.ExternalIssuerMarker)
		if err != nil {
			return err
		}
		if n, _ := tag.RowsAffected(); n == 0 {
			u, getErr := s.GetByID(ctx, id)
			if getErr == nil && u.PasswordHash == auth.ExternalIssuerMarker {
				return fmt.Errorf("account belongs to a trusted issuer: %w", domain.ErrConflict)
			}
			return domain.ErrNotFound
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("set password: %w", err)
	}
	return u, nil
}

// BumpTokenVersion increments token_version for a user, invalidating all
// previously-issued JWT access tokens. Called during logout.
func (s *UserStore) BumpTokenVersion(ctx context.Context, id uuid.UUID) error {
	// lyeve:cross-tenant sys_users logout bumps the account in the caller's own verified token, whose tenant a super admin's X-Tenant-ID can differ from
	tag, err := s.pool.Exec(ctx, `UPDATE sys_users SET token_version = token_version + 1, updated_at = $2, sessions_revoked_at = $2 WHERE id = $1`, id, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("bump token version: %w", err)
	}
	if n, _ := tag.RowsAffected(); n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// EnsureExternalUser returns the local account for a trusted issuer's user,
// creating it on first sight with the given id, and keeps its roles equal to
// what the issuer's policy grants now. The account can never sign in with a
// password: its hash is passwordHash, the caller's no-password marker.
//
// The account belongs to tenantID alone. Its email is the tenant-local key
// and providerEmail, the address the issuer verified or "" for none, is kept
// in provider_email. So an address another tenant holds decides nothing, and
// the first sign-in answers as it does for a free address. Every sign-in
// stamps provider_seen_at, at most once per providerSeenRefresh.
//
// An id that already exists in another tenant is a conflict, as is an address
// an account in tenantID already holds: an issuer's user never takes over a
// local account, and a tenant never holds two accounts for one address.
func (s *UserStore) EnsureExternalUser(ctx context.Context, id uuid.UUID, providerEmail, passwordHash string, roles []string, tenantID string) (*domain.User, error) {
	u, err := s.GetByID(ctx, id)
	if errors.Is(err, domain.ErrNotFound) {
		if u, err = s.createExternalUser(ctx, id, providerEmail, passwordHash, roles, tenantID); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, fmt.Errorf("ensure external user: %w", err)
	}
	if u.TenantID != tenantID {
		return nil, fmt.Errorf("ensure external user: account is in another tenant: %w", domain.ErrConflict)
	}
	// An account that no longer carries the marker is no longer the issuer's:
	// an erasure clears the hash, and the next token must not revive the
	// anonymized row with the issuer's roles.
	if u.PasswordHash != passwordHash {
		return nil, fmt.Errorf("ensure external user: account is no longer the issuer's: %w", domain.ErrConflict)
	}
	if !sameRoles(u.Roles, roles) {
		if u, err = s.changeRoles(ctx, id, roles); err != nil {
			return nil, fmt.Errorf("ensure external user: %w", err)
		}
	}
	if u.ProviderSeenAt == nil || time.Since(*u.ProviderSeenAt) >= providerSeenRefresh {
		if err := s.StampProviderSeen(ctx, tenantID, id); err != nil {
			return nil, fmt.Errorf("ensure external user: %w", err)
		}
		now := time.Now().UTC()
		u.ProviderSeenAt = &now
	}
	return u, nil
}

// CurrentExternalUser returns a trusted issuer's account when a request needs
// no write to it: the account exists in tenantID, still carries passwordHash,
// holds exactly roles and was seen within providerSeenRefresh. Any other case
// answers nil, and the caller runs EnsureExternalUser, which creates the
// account, rewrites its roles or reports the conflict. A request from an
// account that is already current then costs one read and no transaction.
func (s *UserStore) CurrentExternalUser(ctx context.Context, id uuid.UUID, passwordHash string, roles []string, tenantID string) (*domain.User, error) {
	u, err := s.GetByID(ctx, id)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("current external user: %w", err)
	}
	if u.TenantID != tenantID || u.PasswordHash != passwordHash || !sameRoles(u.Roles, roles) ||
		u.ProviderSeenAt == nil || time.Since(*u.ProviderSeenAt) >= providerSeenRefresh {
		return nil, nil
	}
	return u, nil
}

// providerSeenRefresh bounds how often a trusted issuer's requests stamp
// provider_seen_at. Every request through the issuer is a sign-in, and a
// write per request would cost far more than a window counted in days can
// tell apart.
const providerSeenRefresh = time.Hour

// createExternalUser inserts a trusted issuer's account on first sight.
func (s *UserStore) createExternalUser(ctx context.Context, id uuid.UUID, providerEmail, passwordHash string, roles []string, tenantID string) (*domain.User, error) {
	// An asserted value that is not an address is kept as none, the way a
	// machine token without one signs in under the key.
	providerEmail, invalid := accountAddress(providerEmail)
	var providerArg any
	if invalid == nil {
		// Read whatever the outcome, so a tenant that holds the address and
		// one that does not run the same statements before the insert.
		if _, err := s.GetByTenantAddress(ctx, tenantID, providerEmail); err == nil {
			return nil, fmt.Errorf("ensure external user: the tenant holds the address: %w", domain.ErrConflict)
		} else if !errors.Is(err, domain.ErrNotFound) {
			return nil, fmt.Errorf("ensure external user: %w", err)
		}
		providerArg = providerEmail
	}
	rolesArg, err := encodeStringArray(s.pool.Engine(), roles)
	if err != nil {
		return nil, fmt.Errorf("ensure external user: encode roles: %w", err)
	}
	// The savepoint keeps a serialized write's transaction usable when the
	// insert fails, so the read below can still run on Postgres.
	inserted := false
	var u *domain.User
	if err := savepoint(ctx, s.pool.Engine(), "ensure_external_user", func() error {
		var err error
		u, err = s.writeAccount(ctx, id, func(ctx context.Context) error {
			_, err := s.pool.Exec(ctx, `
				INSERT INTO sys_users (id, email, password_hash, roles, tenant_id, provider_email, provider_seen_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				id, core.TenantLocalEmail(id), passwordHash, rolesArg, tenantID, providerArg, time.Now().UTC(),
			)
			inserted = err == nil
			return err
		})
		return err
	}); err != nil {
		// A concurrent first request may have created the same id. Any other
		// failure, an address another subject took in this tenant among
		// them, stays an error.
		if again, getErr := s.GetByID(ctx, id); getErr == nil {
			return again, nil
		}
		if inserted {
			return nil, fmt.Errorf("ensure external user: %w", err)
		}
		return nil, fmt.Errorf("ensure external user: %w: %w", domain.ErrConflict, err)
	}
	return u, nil
}

// SessionsRevokedAt returns when the account's sessions last ended: the last
// time token_version moved. Nil when it never has.
func (s *UserStore) SessionsRevokedAt(ctx context.Context, id uuid.UUID) (*time.Time, error) {
	// lyeve:cross-tenant sys_users by the account id in the caller's own verified token
	row, err := s.pool.QueryRow(ctx, `SELECT sessions_revoked_at FROM sys_users WHERE id = $1`, id)
	if err != nil {
		return nil, fmt.Errorf("sessions revoked at: %w", err)
	}
	var at sql.NullTime
	if err := row.Scan(&at); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sessions revoked at: %w", err)
	}
	if !at.Valid {
		return nil, nil
	}
	t := at.Time.UTC()
	return &t, nil
}

func sameRoles(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, r := range a {
		seen[r]++
	}
	for _, r := range b {
		if seen[r] == 0 {
			return false
		}
		seen[r]--
	}
	return true
}
