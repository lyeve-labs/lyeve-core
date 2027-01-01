package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/lyeve-labs/lyeve-core/internal/cache"
	"github.com/lyeve-labs/lyeve-core/internal/db/dialect"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/sqlx"
)

// ErrContentConflict is returned by Update when the record was modified by
// another request since the caller last read it (optimistic concurrency). It
// wraps domain.ErrConflict, so a caller that answers it says 409, not 503.
var ErrContentConflict = fmt.Errorf("content was modified by another request: %w", domain.ErrConflict)

// ContentStore provides CRUD operations for content entries across all
// configured content schemas. It uses the pool for all queries so that
// tenant isolation (SET search_path / USE database) applied at the
// connection level is respected automatically.
type ContentStore struct {
	pool      DB
	schemas   core.SchemaSource
	itemCache cache.Cache[string, *domain.Content]   // nullable; nil = disabled
	listCache cache.Cache[string, []*domain.Content] // nullable; nil = disabled

	// gen moves before every flush of either cache. A fill that saw it move
	// since its query read a row the flush was meant to drop.
	gen atomic.Uint64

	onInvalidate func(ctx context.Context, inv Invalidation) // nullable

	// shaper turns every write's values into the ones stored. Nil is
	// core.AbsentContentValueShaper, which refuses a document value.
	shaper core.ContentValueShaper

	// ensured records the generated tables this process has already verified
	// to carry the tenant_id column, so the conditional ALTER runs once per
	// table instead of once per request.
	ensured sync.Map

	// dbName is the engine's own database, resolved once for the
	// MySQL/MSSQL table qualification. Resolving per query would log the
	// miss for every test double that does not report a database name.
	dbName     string
	dbNameOnce sync.Once

	// listPlans holds a *listPlan per tenant and schema name.
	listPlans sync.Map

	ListCacheHits   atomic.Uint64
	ListCacheMisses atomic.Uint64

	// onListCacheRead is told whether each cached list read hit. Nil tells
	// nobody.
	onListCacheRead func(hit bool)
}

// NewContentStore constructs a ContentStore backed by the given connection pool and schema registry.
func NewContentStore(pool DB, schemas core.SchemaSource) *ContentStore {
	return &ContentStore{pool: pool, schemas: schemas}
}

// NewContentStoreWithCache constructs a ContentStore that caches GetByID and List results.
func NewContentStoreWithCache(
	pool DB,
	schemas core.SchemaSource,
	itemCache cache.Cache[string, *domain.Content],
	listCache cache.Cache[string, []*domain.Content],
) *ContentStore {
	return &ContentStore{pool: pool, schemas: schemas, itemCache: itemCache, listCache: listCache}
}

// OnListCacheRead sets fn, which is told whether each list read the cache
// could answer was a hit, and returns s. Call it before the store serves a
// read.
func (s *ContentStore) OnListCacheRead(fn func(hit bool)) *ContentStore {
	s.onListCacheRead = fn
	return s
}

// WithValueShaper sets the shaper every write's values pass before the row
// is written, and returns s. Call it before the store serves a
// write. A store without one refuses a write that names a document field.
func (s *ContentStore) WithValueShaper(shaper core.ContentValueShaper) *ContentStore {
	s.shaper = shaper
	return s
}

// shape answers the values a write stores, from the registered shaper. A
// refusal wraps domain.ErrValidation and a *core.ContentValueError naming
// each field. A shaper that could not answer, or no shaper for a document
// value, is the shaper's error, which wraps core.ErrNoSchemaEngine when none
// is registered.
func (s *ContentStore) shape(ctx context.Context, sc *domain.Schema, data map[string]any) (map[string]any, error) {
	shaper := s.shaper
	if shaper == nil {
		shaper = core.AbsentContentValueShaper{}
	}
	shaped, failures, err := shaper.ShapeValues(ctx, sc, data)
	if err != nil {
		return nil, fmt.Errorf("shape content values: %w", err)
	}
	if len(failures) > 0 {
		return nil, fmt.Errorf("%w: %w", domain.ErrValidation, &core.ContentValueError{Failures: failures})
	}
	return shaped, nil
}

// schema answers a content type's definition. A supplied engine reports an
// unknown content type with a public sentinel, the schema one or the plain
// not found. Joining the kernel's own keeps every caller's
// errors.Is(err, domain.ErrNotFound) working, so a name nobody defined is a
// 404 rather than an outage.
func (s *ContentStore) schema(ctx context.Context, schemaName string) (*domain.Schema, error) {
	sc, err := s.schemas.GetByName(ctx, schemaName)
	if err != nil {
		if errors.Is(err, core.ErrSchemaNotFound) || errors.Is(err, core.ErrNotFound) {
			return nil, fmt.Errorf("%w: %w", domain.ErrNotFound, err)
		}
		return nil, err
	}
	return sc, nil
}

// table returns the physical table name for a schema, validating the schema
// exists. The returned name is engine-qualified so it resolves on a
// tenant-scoped MySQL/MSSQL connection. Postgres resolves through search_path.
// Tables created by engines without tenant isolation get their tenant_id
// column added on first use (once per process).
func (s *ContentStore) table(ctx context.Context, schemaName string) (*domain.Schema, string, error) {
	sc, err := s.schema(ctx, schemaName)
	if err != nil {
		return nil, "", err
	}
	table := domain.TableName(schemaName)
	if err := s.ensureTable(ctx, table); err != nil {
		return nil, "", fmt.Errorf("content: ensure tenant column: %w", err)
	}
	return sc, s.qualify(table), nil
}

// qualify returns the runtime SQL reference for a generated table, naming the
// engine's own database explicitly on MySQL/MSSQL so the shared table still
// resolves on a tenant-scoped connection.
func (s *ContentStore) qualify(table string) string {
	s.dbNameOnce.Do(func() { s.dbName = DatabaseNameOf(s.pool) })
	return qualifyGeneratedTable(s.pool.Engine(), s.dbName, table)
}

// ensureTable adds the tenant_id column to a generated table when this
// process has not already verified it. Tables created by engines without
// tenant isolation are healed on first use rather than failing every query.
func (s *ContentStore) ensureTable(ctx context.Context, table string) error {
	if _, ok := s.ensured.Load(table); ok {
		return nil
	}
	s.dbNameOnce.Do(func() { s.dbName = DatabaseNameOf(s.pool) })
	ref := qualifyGeneratedTable(s.pool.Engine(), s.dbName, table)
	if _, err := s.pool.Exec(asTableRepair(ctx), AddTenantColumnIfMissingSQL(s.pool.Engine(), ref, table, s.dbName)); err != nil {
		if isDuplicateColumnError(err, s.pool.Engine()) {
			s.ensured.Store(table, struct{}{})
			return nil
		}
		return fmt.Errorf("ensure tenant column on %s: %w", table, err)
	}
	s.ensured.Store(table, struct{}{})
	return nil
}

// cacheItemKey returns a stable cache key for a single item. Tenant-scoped:
// two tenants reading the same record id must never share a cache entry.
func cacheItemKey(tenantID, schemaName string, id uuid.UUID) string {
	return tenantID + ":" + schemaName + ":" + id.String()
}

// cacheListKey returns a stable cache key for a list query. The rows the
// caller reaches are part of it, so no page is served to a caller who reaches
// other rows. A list that reaches rows through a parent is never cached.
func cacheListKey(tenantID, schemaName string, q ListQuery) string {
	h := fmt.Sprintf("%s:%s:l=%d:o=%d", tenantID, schemaName, q.Limit, q.Offset)
	if len(q.Filters) > 0 {
		b, _ := json.Marshal(q.Filters)
		h += ":f=" + string(b)
	}
	if len(q.Ranges) > 0 {
		b, _ := json.Marshal(q.Ranges)
		h += ":r=" + string(b)
	}
	if len(q.Conditions) > 0 {
		b, _ := json.Marshal(q.Conditions)
		h += ":c=" + string(b)
	}
	if q.Sort.Column != "" {
		h += ":s=" + q.Sort.String()
	}
	if !q.Rows.All {
		h += ":own=" + q.Rows.Owner.String() + ":org=" + q.Rows.Org.String()
	}
	return h
}

// Invalidation is what one write changed: the rows of Schema in Tenant, every
// type's rows in Tenant when Schema is empty, or, with Every set, anything,
// for a write whose rows the store cannot name. Schema is the name the type
// is stored under. A write reaches the cached items and lists of that scope
// only, because a cached list reads rows of its own type alone.
type Invalidation struct {
	Schema string
	Tenant string
	Every  bool
}

// OnInvalidate registers fn to run after a write invalidates this store's
// caches, with what the write changed. The runtime uses it to tell the other
// replicas, whose in-memory caches this write cannot reach. Call it before
// the store serves traffic.
func (s *ContentStore) OnInvalidate(fn func(ctx context.Context, inv Invalidation)) {
	s.onInvalidate = fn
}

// invalidateSchema flushes all item and list caches for a schema on any write.
// A write that joined a caller's transaction flushes once that transaction
// commits: until then a reader still gets the old row from the database, and
// a flush before the commit would let it cache that row past it.
func (s *ContentStore) invalidateSchema(ctx context.Context, schemaName string, id uuid.UUID) {
	afterCommit(ctx, func(ctx context.Context) { s.flushSchema(ctx, schemaName, id, false) })
}

// invalidateTenant is invalidateSchema for a write that changed rows of other
// types too, as a delete does through the foreign keys pointing at its row:
// every cached item of the tenant goes, here and on the other replicas.
func (s *ContentStore) invalidateTenant(ctx context.Context, schemaName string, id uuid.UUID) {
	afterCommit(ctx, func(ctx context.Context) { s.flushSchema(ctx, schemaName, id, true) })
}

// flushSchema drops what a committed write changed, here and on the other
// replicas. schemaName is the name the type is stored under, which every
// cache key holds, so a write by another spelling drops the same entries.
func (s *ContentStore) flushSchema(ctx context.Context, schemaName string, id uuid.UUID, wholeTenant bool) {
	tenantID := tenant.ID(ctx)
	scope := schemaName
	if wholeTenant {
		scope = ""
	}
	if s.onInvalidate != nil && (s.itemCache != nil || s.listCache != nil) {
		s.onInvalidate(ctx, Invalidation{Schema: scope, Tenant: tenantID})
	}
	s.gen.Add(1)
	if s.itemCache != nil {
		if wholeTenant {
			deleteMatching(ctx, s.itemCache, func(key string) bool { return strings.HasPrefix(key, tenantID+":") })
		} else {
			_ = s.itemCache.Delete(ctx, cacheItemKey(tenantID, schemaName, id)) // err suppressed: cache is best-effort
		}
	}
	deleteMatching(ctx, s.listCache, cacheKeysOf(tenantID, scope))
}

// cacheKeysOf matches the cached items and lists of schemaName in one tenant,
// or of every type of the tenant when it is empty. A write drops the lists of
// the type it wrote. A cached list reads rows of its own type only, because a
// list with a path is never cached and populate reads the related rows apart
// from the page. A delete changes rows of other types through their foreign
// keys, so it drops every list of the tenant. Neither a schema name nor a
// tenant slug holds a colon.
func cacheKeysOf(tenantID, schemaName string) func(string) bool {
	prefix := tenantID + ":"
	if schemaName != "" {
		prefix += schemaName + ":"
	}
	return func(key string) bool { return strings.HasPrefix(key, prefix) }
}

// fillItem caches a row read at generation gen. The check follows the Set
// because a flush between a check and the Set would go unseen, and the row it
// was meant to drop would stay until the TTL.
func (s *ContentStore) fillItem(ctx context.Context, key string, c *domain.Content, gen uint64) {
	_ = s.itemCache.Set(ctx, key, cloneContent(c), 0) // err suppressed: cache is best-effort
	if s.gen.Load() != gen {
		_ = s.itemCache.Delete(ctx, key) // err suppressed: cache is best-effort
	}
}

// fillList is fillItem for a page.
func (s *ContentStore) fillList(ctx context.Context, key string, items []*domain.Content, gen uint64) {
	_ = s.listCache.Set(ctx, key, cloneContents(items), 0) // err suppressed: cache is best-effort
	if s.gen.Load() != gen {
		_ = s.listCache.Delete(ctx, key) // err suppressed: cache is best-effort
	}
}

// Caching reports whether reads are served through both caches. A store
// built without them reads the database on every request.
func (s *ContentStore) Caching() bool { return s.itemCache != nil && s.listCache != nil }

// FlushCaches drops every cached item and list entry. Callers use it when the
// backing schema changes: the cached rows carry the pre-migration column set,
// which a schema edit alone would leave in place until the TTL lapsed. It also
// drops the list plans, so a deleted schema's definition is not kept.
func (s *ContentStore) FlushCaches(ctx context.Context) {
	s.listPlans.Clear()
	s.gen.Add(1)
	if s.itemCache != nil {
		_ = s.itemCache.Flush(ctx) // err suppressed: cache is best-effort
	}
	if s.listCache != nil {
		_ = s.listCache.Flush(ctx) // err suppressed: cache is best-effort
	}
}

// FlushTenantSchema drops what another replica's write in one tenant changed:
// the cached items and lists of schemaName, or of every type when it is
// empty, the same scope the writing replica dropped. Every other tenant's
// entries stay. A cache that cannot delete by key is flushed whole.
func (s *ContentStore) FlushTenantSchema(ctx context.Context, tenantID, schemaName string) {
	s.gen.Add(1)
	match := cacheKeysOf(tenantID, schemaName)
	deleteMatching(ctx, s.itemCache, match)
	deleteMatching(ctx, s.listCache, match)
}

// deleteMatching removes the entries of c whose key match accepts.
func deleteMatching[V any](ctx context.Context, c cache.Cache[string, V], match func(string) bool) {
	if c == nil {
		return
	}
	if d, ok := c.(interface {
		DeleteFunc(context.Context, func(string) bool) int
	}); ok {
		d.DeleteFunc(ctx, match)
		return
	}
	_ = c.Flush(ctx) // err suppressed: cache is best-effort
}

// FlushWritten drops every cached item and list after a write the store did
// not make, such as a batch a plugin inserted with its own SQL, and tells the
// other replicas as the store's own writes do. The written ids are unknown,
// so every cached item goes along with the lists.
func (s *ContentStore) FlushWritten(ctx context.Context, schemaName string) {
	if s.onInvalidate != nil && (s.itemCache != nil || s.listCache != nil) {
		s.onInvalidate(ctx, Invalidation{Schema: schemaName, Every: true})
	}
	s.FlushCaches(ctx)
}

// Insert creates a new row in the collection table, tagged with the request's
// tenant. Only keys matching defined (non-system) field names are written,
// with _status on a schema with draft and publish. Unknown keys are ignored.
func (s *ContentStore) Insert(ctx context.Context, schemaName string, data map[string]any) (*domain.Content, error) {
	sc, table, err := s.table(ctx, schemaName)
	if err != nil {
		return nil, fmt.Errorf("content insert: resolve table: %w", err)
	}
	if data, err = s.shape(ctx, sc, data); err != nil {
		return nil, fmt.Errorf("content insert: %w", err)
	}

	if _, _, err := contentStatus(sc, data); err != nil {
		return nil, fmt.Errorf("content insert: %w", err)
	}
	rel, err := s.prepareBodyRelations(ctx, schemaName, sc, data)
	if err != nil {
		return nil, fmt.Errorf("content insert: %w", err)
	}
	var result *domain.Content
	err = s.writeWithRelations(ctx, insertRelationValues(sc, data), rel, func(ctx context.Context) error {
		var werr error
		if result, werr = s.insertRow(ctx, sc, schemaName, table, data); werr != nil {
			return werr
		}
		return rel.apply(ctx, s, result.ID)
	})
	if err != nil {
		return nil, err
	}
	s.invalidateSchema(ctx, sc.Name, result.ID)
	return result, nil
}

// insertRow writes one new row under an id the database or the dialect
// mints and reads it back.
func (s *ContentStore) insertRow(ctx context.Context, sc *domain.Schema, schemaName, table string, data map[string]any) (*domain.Content, error) {
	d := dialect.Must(s.pool.Engine())
	tenantID := tenant.ID(ctx)
	cols, args, err := buildInsert(sc, data, d)
	if err != nil {
		return nil, fmt.Errorf("content insert: %w", err)
	}
	cols, args = appendStamps(ctx, sc, d, cols, args)
	cols = append([]string{d.QuoteIdentifier(TenantColumnName)}, cols...)
	args = append([]any{tenantID}, args...)

	// PostgreSQL supports RETURNING. MySQL and MSSQL do not.
	if s.pool.Engine() == "postgres" {
		ph := placeholders(len(args))
		row, qErr := s.pool.QueryRow(ctx,
			fmt.Sprintf(`INSERT INTO %s AS r (%s) VALUES (%s) RETURNING %s`,
				table, strings.Join(cols, ", "), ph, writtenRowColumns(s.pool.Engine(), sc)),
			args...,
		)
		if qErr != nil {
			return nil, fmt.Errorf("content insert: %w", qErr)
		}
		return scanWrittenRow(s.pool.Engine(), row, schemaName, sc)
	}

	// MySQL / MSSQL: generate UUID in Go, INSERT with explicit id, then SELECT.
	newID := uuid.New()
	cols = append([]string{"id"}, cols...)
	args = append([]any{newID}, args...)
	ph := placeholders(len(args))
	if _, err := s.pool.Exec(ctx,
		fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`, table, strings.Join(cols, ", "), ph),
		args...,
	); err != nil {
		return nil, fmt.Errorf("content insert: %w", err)
	}
	row, qErr := s.pool.QueryRow(ctx, writtenRowSelect(s.pool.Engine(), sc, table), newID, tenantID)
	if qErr != nil {
		return nil, fmt.Errorf("content insert select: %w", qErr)
	}
	result, err := scanWrittenRow(s.pool.Engine(), row, schemaName, sc)
	if err != nil {
		return nil, fmt.Errorf("content insert select: %w", err)
	}
	return result, nil
}

// InsertWithID inserts a content row under an explicit id. A caller that keeps
// its own source of truth mirrors rows into the per-schema table this way, so
// the mirrored row shares its id with the source record and later updates and
// deletes land on the same row.
func (s *ContentStore) InsertWithID(ctx context.Context, schemaName string, id uuid.UUID, data map[string]any) (*domain.Content, error) {
	sc, err := s.schema(ctx, schemaName)
	if err != nil {
		return nil, fmt.Errorf("content insert: resolve table: %w", err)
	}
	if data, err = s.shape(ctx, sc, data); err != nil {
		return nil, fmt.Errorf("content insert: %w", err)
	}
	return s.insertShapedWithID(ctx, schemaName, id, data, time.Time{})
}

// insertShapedWithID is InsertWithID for data the shaper already answered.
// A non-zero createdAt is the new row's creation time.
func (s *ContentStore) insertShapedWithID(ctx context.Context, schemaName string, id uuid.UUID, data map[string]any, createdAt time.Time) (*domain.Content, error) {
	sc, table, err := s.table(ctx, schemaName)
	if err != nil {
		return nil, fmt.Errorf("content insert: resolve table: %w", err)
	}

	if _, _, err := contentStatus(sc, data); err != nil {
		return nil, fmt.Errorf("content insert: %w", err)
	}
	rel, err := s.prepareBodyRelations(ctx, schemaName, sc, data)
	if err != nil {
		return nil, fmt.Errorf("content insert: %w", err)
	}
	var result *domain.Content
	err = s.writeWithRelations(ctx, insertRelationValues(sc, data), rel, func(ctx context.Context) error {
		var werr error
		if result, werr = s.insertRowWithID(ctx, sc, schemaName, table, id, data, createdAt); werr != nil {
			return werr
		}
		return rel.apply(ctx, s, id)
	})
	if err != nil {
		return nil, err
	}
	s.invalidateSchema(ctx, sc.Name, result.ID)
	return result, nil
}

// insertRowWithID writes one new row under id and reads it back. The row
// takes createdAt as its creation time, or the column default when it is zero.
func (s *ContentStore) insertRowWithID(ctx context.Context, sc *domain.Schema, schemaName, table string, id uuid.UUID, data map[string]any, createdAt time.Time) (*domain.Content, error) {
	d := dialect.Must(s.pool.Engine())
	tenantID := tenant.ID(ctx)
	cols, args, err := buildInsert(sc, data, d)
	if err != nil {
		return nil, fmt.Errorf("content insert: %w", err)
	}
	if !createdAt.IsZero() {
		cols = append(cols, d.QuoteIdentifier("created_at"))
		args = append(args, createdAt.UTC())
	}
	cols = append([]string{"id", d.QuoteIdentifier(TenantColumnName)}, cols...)
	args = append([]any{id, tenantID}, args...)
	ph := placeholders(len(args))

	if s.pool.Engine() == "postgres" {
		row, qErr := s.pool.QueryRow(ctx,
			fmt.Sprintf(`INSERT INTO %s AS r (%s) VALUES (%s) RETURNING %s`,
				table, strings.Join(cols, ", "), ph, writtenRowColumns(s.pool.Engine(), sc)),
			args...,
		)
		if qErr != nil {
			return nil, fmt.Errorf("content insert: %w", qErr)
		}
		return scanWrittenRow(s.pool.Engine(), row, schemaName, sc)
	}

	// MySQL / MSSQL: no RETURNING. Read back the row just written.
	if _, err := s.pool.Exec(ctx,
		fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`, table, strings.Join(cols, ", "), ph),
		args...,
	); err != nil {
		return nil, fmt.Errorf("content insert: %w", err)
	}
	row, qErr := s.pool.QueryRow(ctx, writtenRowSelect(s.pool.Engine(), sc, table), id, tenantID)
	if qErr != nil {
		return nil, fmt.Errorf("content insert select: %w", qErr)
	}
	result, err := scanWrittenRow(s.pool.Engine(), row, schemaName, sc)
	if err != nil {
		return nil, fmt.Errorf("content insert select: %w", err)
	}
	return result, nil
}

// UpsertContent writes a content row under an explicit id, updating an
// existing row or inserting a missing one. It is the mirror primitive behind
// core.ContentWriter: a caller with its own source of truth keeps the
// per-schema table, which the public routes read, aligned with it.
//
// A soft-deleted row under id is refused with domain.ErrConflict. The update
// skips it as every reader does, and an insert under its id would fail on the
// key it still holds. A write that reaches a deleted row is racing its delete,
// so the row stays deleted rather than coming back.
func (s *ContentStore) UpsertContent(ctx context.Context, schemaName string, id uuid.UUID, data map[string]any) error {
	return s.UpsertContentChecked(ctx, schemaName, id, data, nil, nil)
}

// UpsertContentChecked is UpsertContent, and runs beforeInsert with the
// caller's ctx before it inserts a row, whether the row was missing or the
// update met ErrContentConflict and fell back to the insert. An update of an
// existing row never runs it. beforeUpdate runs first instead when the
// tenant holds a row under id, with the row's data as stored. An error from
// either comes back as it is, and nothing is written. Nil for both is
// UpsertContent.
func (s *ContentStore) UpsertContentChecked(ctx context.Context, schemaName string, id uuid.UUID, data map[string]any, beforeUpdate func(context.Context, map[string]any) error, beforeInsert func(context.Context) error) error {
	return s.upsert(ctx, schemaName, id, data, time.Time{}, beforeUpdate, beforeInsert)
}

// ProjectContent is UpsertContent for a caller that keeps each row's
// creation time in its own record. A row it inserts takes createdAt as its
// created_at, so rows inserted in one transaction keep the order their
// records were created in rather than sharing the transaction's start. An
// update of an existing row never moves created_at. A zero createdAt leaves
// the column default, as UpsertContent does.
func (s *ContentStore) ProjectContent(ctx context.Context, schemaName string, id uuid.UUID, data map[string]any, createdAt time.Time) error {
	return s.upsert(ctx, schemaName, id, data, createdAt, nil, nil)
}

func (s *ContentStore) upsert(ctx context.Context, schemaName string, id uuid.UUID, data map[string]any, createdAt time.Time, beforeUpdate func(context.Context, map[string]any) error, beforeInsert func(context.Context) error) error {
	sc, err := s.schema(ctx, schemaName)
	if err != nil {
		return fmt.Errorf("content upsert: resolve table: %w", err)
	}
	if data, err = s.shape(ctx, sc, data); err != nil {
		return fmt.Errorf("content upsert: %w", err)
	}
	if beforeUpdate != nil {
		existing, err := s.GetByID(ctx, schemaName, id)
		switch {
		case err == nil:
			if err := beforeUpdate(ctx, existing.Data); err != nil {
				return err
			}
		case !errors.Is(err, domain.ErrNotFound):
			return err
		}
	}
	if _, err := s.updateShaped(ctx, schemaName, id, data, time.Time{}); err == nil {
		return nil
	} else if !errors.Is(err, ErrContentConflict) && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	deleted, err := s.softDeleted(ctx, schemaName, id)
	if err != nil {
		return err
	}
	if deleted {
		return fmt.Errorf("content %s %s was deleted: %w", schemaName, id, domain.ErrConflict)
	}
	if beforeInsert != nil {
		if err := beforeInsert(ctx); err != nil {
			return err
		}
	}
	_, err = s.insertShapedWithID(ctx, schemaName, id, data, createdAt)
	return err
}

// softDeleted reports whether the caller's tenant holds a soft-deleted row
// under id.
func (s *ContentStore) softDeleted(ctx context.Context, schemaName string, id uuid.UUID) (bool, error) {
	sc, table, err := s.table(ctx, schemaName)
	if err != nil || !sc.WithSoftDelete {
		return false, err
	}
	row, err := s.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NOT NULL`, table),
		id, tenant.ID(ctx))
	if err != nil {
		return false, fmt.Errorf("content deleted row: %w", err)
	}
	var n int
	if err := row.Scan(&n); err != nil {
		return false, fmt.Errorf("content deleted row: %w", err)
	}
	return n > 0, nil
}

// List returns up to limit rows from the calling tenant's collection table
// in the default order, filtered by exact-match values. See ListPage.
func (s *ContentStore) List(ctx context.Context, schemaName string, limit, offset int, filters map[string]any) ([]*domain.Content, error) {
	return s.ListPage(ctx, schemaName, ListQuery{Limit: limit, Offset: offset, Filters: filters, Rows: everyRow})
}

// ListPage returns up to q.Limit rows from the calling tenant's collection
// table. With no sort the order is created_at DESC, then id DESC. Rows can
// share a created_at: Postgres stamps every row of one transaction with one
// time, and MySQL every row of one statement. Offset pages over tied rows can
// repeat some and skip others, so the unique id breaks the tie, and it breaks
// a tie on a sort field the same way. q.Filters maps column names to
// exact-match values, q.Ranges to bounds and q.Conditions holds the other
// operators (safe: column names come from schema). A condition whose key is
// a path reads a related entry's field, under q.PathGate. Only the rows
// q.Rows covers are listed. User-defined field values are returned inside
// Content.Data.
func (s *ContentStore) ListPage(ctx context.Context, schemaName string, q ListQuery) ([]*domain.Content, error) {
	limit, offset := q.Limit, q.Offset
	// limit<=0 means "no rows" per the pagination contract. MSSQL rejects
	// FETCH NEXT 0 ROWS ONLY, so short-circuit before building the query.
	if limit <= 0 {
		return []*domain.Content{}, nil
	}

	// Every list resolves its schema before the cache, so the key names the
	// type as it is stored, which is what a write drops whatever spelling it
	// came by. A filtered or sorted list also keys each value as the column
	// compares it (10 and 10.00 on a decimal field are one entry) and names
	// only a sort the schema allows.
	sc, table, err := s.table(ctx, schemaName)
	if err != nil {
		return nil, err
	}
	var paths []pathCondition
	if q, paths, err = s.typedQuery(ctx, schemaName, sc, q); err != nil {
		return nil, err
	}

	// Cache read. A list with a path is never cached: it reads rows of other
	// types, whose writes flush only their own lists, and which of those rows
	// count follows the caller's rights there. A list that reaches rows
	// through their parent reads another type the same way.
	tenantID := tenant.ID(ctx)
	cached := s.listCache != nil && writeTx(ctx) == nil && len(paths) == 0 && q.Rows.Parent == nil
	gen := s.gen.Load()
	if cached {
		key := cacheListKey(tenantID, sc.Name, q)
		page, ok := s.listCache.Get(ctx, key)
		if s.onListCacheRead != nil {
			s.onListCacheRead(ok)
		}
		if ok {
			s.ListCacheHits.Add(1)
			// Copied: callers decorate Data in place. See content_clone.go.
			return cloneContents(page), nil
		}
		s.ListCacheMisses.Add(1)
	}

	plan := s.listPlanFor(tenantID, schemaName, sc)
	where, args, err := s.listWhere(ctx, plan, table, q, paths)
	if err != nil {
		return nil, err
	}
	d, narrowed := plan.dialect, q.narrowed(paths)
	orderBy, pageOrder := "created_at DESC, id DESC", "r.created_at DESC, r.id DESC"
	if q.Sort.Column != "" {
		orderBy = q.Sort.orderBy(d)
		pageOrder = orderBy
	}
	// The inner query chooses the page's ids and the outer one projects
	// those rows alone. In one select list the database projected every row
	// before the offset dropped it, so a page at offset N built N objects.
	// The outer order is the inner one over the same rows, and the id makes
	// it total, so the page keeps its order.
	page := func(where, order string, limit, offset int) ([]*domain.Content, error) {
		args[1], args[2] = limit, offset
		rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT r.id, r.created_at, r.updated_at,
		       %s
		FROM (
			SELECT r.id
			FROM %s r
			%s
			ORDER BY %s
			%s
		) k
		JOIN %s r ON r.id = k.id AND r.%s
		ORDER BY %s%s`, plan.selectExpr, table, where, order, plan.pagination, table, plan.tenantClause, pageOrder, q.Sort.pagePlan(d, sc, narrowed, offset)),
			args...,
		)
		if err != nil {
			return nil, fmt.Errorf("content list %s: %w", table, err)
		}
		defer rows.Close()

		items := make([]*domain.Content, 0)
		for rows.Next() {
			c, err := scanFullRow(s.pool.Engine(), rows, schemaName, sc)
			if err != nil {
				return nil, err
			}
			items = append(items, c)
		}
		return items, rows.Err()
	}
	// The count binds the page's arguments, limit and offset included, so it
	// closes with an order and a window that keep its one row.
	count := func(where string) (int, error) {
		args[1], args[2] = 1, 0
		row, err := s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+table+" r "+where+" ORDER BY 1 "+plan.pagination+q.Sort.freshPlan(d, sc, narrowed, ""), args...)
		if err != nil {
			return 0, fmt.Errorf("content list %s: %w", table, err)
		}
		var n int
		if err := row.Scan(&n); err != nil {
			return 0, fmt.Errorf("content list %s: %w", table, err)
		}
		return n, nil
	}
	var items []*domain.Content
	if q.Sort.Column != "" && !systemTimestamp(q.Sort.Column) && indexedField(sc, q.Sort.Column) {
		items, err = q.Sort.page(d, where, page, count, limit, offset)
	} else {
		items, err = page(where, orderBy, limit, offset)
	}
	if err != nil {
		return nil, err
	}
	// Cache write: skip for oversized limits (abusive or direct-caller paths).
	// The handler clamps to ≤200. This guard covers unclamped callers.
	if cached && limit <= 200 {
		key := cacheListKey(tenantID, sc.Name, q)
		// The cache keeps its own copy so that what it holds stays as the
		// database returned it, whatever the caller does to the page it got.
		s.fillList(ctx, key, items, gen)
	}
	return items, nil
}

// typedQuery answers q with each value it binds parsed by the type of the
// field it names, and its conditions on related entries apart. A query that
// binds nothing and sorts by nothing comes back as it is.
func (s *ContentStore) typedQuery(ctx context.Context, schemaName string, sc *domain.Schema, q ListQuery) (ListQuery, []pathCondition, error) {
	if len(q.Filters) == 0 && len(q.Ranges) == 0 && len(q.Conditions) == 0 && q.Sort.Column == "" {
		return q, nil, nil
	}
	var (
		paths []pathCondition
		err   error
	)
	if q.Filters, err = typedFilters(sc, q.Filters); err != nil {
		return q, nil, err
	}
	if q.Ranges, err = typedRanges(sc, q.Ranges); err != nil {
		return q, nil, err
	}
	if q.Conditions, paths, err = s.pathConditions(ctx, schemaName, sc, q.Conditions, q.PathGate); err != nil {
		return q, nil, err
	}
	if q.Conditions, err = typedConditions(sc, q.Conditions); err != nil {
		return q, nil, err
	}
	_, err = orderedField(sc, q.Sort.Column)
	return q, paths, err
}

// listWhere answers the WHERE clause of a read of table under the alias r
// that takes q, as typedQuery answered it, and the arguments the statement
// binds. The clause holds the rows to the tenant, to the ones not deleted, to
// the published ones unless a filter names a status, to every filter, range
// and condition of q, and to the rows q.Rows covers. A list and a count of
// the same rows both read through it, so they agree.
//
// The first three arguments are the tenant, the limit and the offset, which
// plan.pagination reads, so the statement has to end with it.
func (s *ContentStore) listWhere(ctx context.Context, plan *listPlan, table string, q ListQuery, paths []pathCondition) (string, []any, error) {
	for key := range q.Filters {
		if !plan.allowed[key] {
			return "", nil, fmt.Errorf("%w: unknown filter key %q", domain.ErrBadRequest, key)
		}
	}

	d, sc := plan.dialect, plan.sc
	// $1=tenant, $2=limit, $3=offset; filter clauses start at $4.
	args := []any{tenant.ID(ctx), q.Limit, q.Offset}
	whereClauses := []string{plan.tenantClause}
	if sc.WithSoftDelete {
		whereClauses = append(whereClauses, "deleted_at IS NULL")
	}
	// Default to published content unless caller explicitly sets _status in filters.
	if sc.WithDraftPublish {
		if _, hasStatus := q.Filters["_status"]; !hasStatus {
			whereClauses = append(whereClauses, "(_status = 'published' OR _status IS NULL)")
		}
	}
	// The keys go in sorted order, so one set of filters is one statement
	// text however the map is walked. The statement caches on the
	// connection and the plan caches on the server match by that text.
	i := 4
	for _, col := range slices.Sorted(maps.Keys(q.Filters)) {
		// col is allowlist-validated above. Quote so reserved-word field names
		// (e.g. "order") don't break the query.
		f, _ := filterField(sc, col)
		whereClauses = append(whereClauses, compareClause(s.pool.Engine(), f, d.QuoteIdentifier(col), "=", fieldParam(s.pool.Engine(), f, i)))
		args = append(args, q.Filters[col])

		i++
	}
	for _, col := range slices.Sorted(maps.Keys(q.Ranges)) {
		bound := q.Ranges[col]
		for _, b := range []struct {
			op string
			v  any
		}{{">=", bound.GTE}, {"<=", bound.LTE}, {">", bound.GT}, {"<", bound.LT}} {
			if b.v == nil {
				continue
			}
			whereClauses = append(whereClauses, fmt.Sprintf("r.%s %s %s", d.QuoteIdentifier(col), b.op, filterParam(s.pool.Engine(), sc, col, i)))
			args = append(args, b.v)
			i++
		}
	}
	for _, c := range q.Conditions {
		clause, cargs, err := conditionClause(s.pool.Engine(), sc, c, i)
		if err != nil {
			return "", nil, err
		}
		whereClauses = append(whereClauses, clause)
		args = append(args, cargs...)
		i += len(cargs)
	}
	for _, p := range paths {
		clause, pargs, err := s.pathClause(ctx, p, i)
		if err != nil {
			return "", nil, err
		}
		whereClauses = append(whereClauses, clause)
		args = append(args, pargs...)
		i += len(pargs)
	}
	where := ""
	if len(whereClauses) > 0 {
		where = "WHERE " + strings.Join(whereClauses, " AND ")
	}
	reached, rargs := s.listReachWhere(ctx, q.Rows, table, i)
	where += reached
	args = append(args, rargs...)
	return where, args, nil
}

// listPlan is the part of a list query that follows from the schema
// definition alone: the columns a filter may name, the projection and the
// pagination.
type listPlan struct {
	sc           *domain.Schema
	dialect      dialect.Dialect
	allowed      map[string]bool
	tenantClause string
	selectExpr   string
	pagination   string
}

// listPlanFor answers the list plan for sc, built once per definition. A
// schema source caches what it hands out, so the same pointer is the same
// definition, and a changed definition arrives as a new pointer, which builds
// a new plan.
func (s *ContentStore) listPlanFor(tenantID, schemaName string, sc *domain.Schema) *listPlan {
	key := tenantID + "\x00" + schemaName
	if v, ok := s.listPlans.Load(key); ok {
		if p := v.(*listPlan); p.sc == sc {
			return p
		}
	}
	d := dialect.Must(s.pool.Engine())
	allowed := map[string]bool{
		"id":         true,
		"created_at": true,
		"updated_at": true,
		"_status":    true,
		"deleted_at": true,
	}
	for _, f := range sc.Fields {
		// A to-many relation holds no column on this table, so a filter
		// naming it is an unknown key rather than SQL naming a column that
		// does not exist.
		if isVirtualRelationField(f) {
			continue
		}
		allowed[fieldColumn(f)] = true
	}
	p := &listPlan{
		sc:           sc,
		dialect:      d,
		allowed:      allowed,
		tenantClause: d.QuoteIdentifier(TenantColumnName) + " = $1",
		selectExpr:   dataColumnExpr(s.pool.Engine(), sc, "r"),
		// $2=limit, $3=offset. PostgreSQL and MySQL use LIMIT and OFFSET,
		// SQL Server OFFSET and FETCH.
		pagination: dialect.LimitOffsetPlaceholders(d, 2, 3),
	}
	s.listPlans.Store(key, p)
	return p
}

// typedFilters answers filters with each value parsed by the type of the
// field it names, in a new map: an int64 for an integer field and the
// canonical text for a decimal or number field. Bound as the text the caller
// sent, MySQL compares a BIGINT or a DECIMAL column with a string as a
// double, so 9007199254740993 would match 9007199254740992 too, and "abc"
// would match 0.
// A value its field cannot hold is domain.ErrBadRequest. Every other value is
// kept as the caller sent it.
func typedFilters(sc *domain.Schema, filters map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(filters))
	for col, val := range filters {
		f, ok := filterField(sc, col)
		if !ok || val == nil {
			out[col] = val
			continue
		}
		typed, err := filterValue(f, val)
		if err != nil {
			return nil, err
		}
		out[col] = typed
	}
	return out, nil
}

// filterValue parses one filter value by its field's type.
func filterValue(f domain.SchemaField, val any) (any, error) {
	switch f.FieldType {
	case "integer":
		n, err := core.IntegerValue(val)
		if err != nil {
			return nil, fmt.Errorf("%w: filter %q: %w", domain.ErrBadRequest, f.Name, err)
		}
		return n, nil
	case "decimal":
		p, sc := core.DecimalSpec(f)
		text, err := core.DecimalValue(val, p, sc)
		if errors.Is(err, core.ErrDecimalSpec) {
			// The definition is broken, not the caller's value.
			return nil, fmt.Errorf("content list: field %q: %w", f.Name, err)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: filter %q: %w", domain.ErrBadRequest, f.Name, err)
		}
		return text, nil
	case "number":
		n, err := numberFilter(val)
		if err != nil {
			return nil, fmt.Errorf("%w: filter %q: %w", domain.ErrBadRequest, f.Name, err)
		}
		return n, nil
	}
	return val, nil
}

// maxNumberFilter is 10^28. A number column holds less on MySQL and SQL
// Server, DECIMAL(38,10) and NUMERIC(38,10), so no stored value equals a
// filter past it, and casting one to the column's type overflows.
const maxNumberFilter = 1e28

// numberFilter answers the text a number filter is bound as, one text per
// value: 10 and 10.0 are both 10. strconv.ParseFloat is the guard, and NaN,
// an infinity and a magnitude of 10^28 or more are core.ErrNumericForm. A
// plain decimal keeps every digit it was sent with, because a row written
// from that text holds them all and a float64 would round them away. Only an
// exponent is read through the float64.
func numberFilter(val any) (string, error) {
	var text string
	switch v := val.(type) {
	case string:
		text = v
	case json.Number:
		text = string(v)
	case float64:
		text = strconv.FormatFloat(v, 'f', -1, 64)
	case float32:
		text = strconv.FormatFloat(float64(v), 'f', -1, 64)
	default:
		n, err := core.IntegerValue(val)
		if err != nil {
			return "", err
		}
		return strconv.FormatInt(n, 10), nil
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) >= maxNumberFilter {
		return "", fmt.Errorf("%w: %q", core.ErrNumericForm, text)
	}
	if plain, ok := plainDecimal(text); ok {
		return plain, nil
	}
	if f == 0 {
		f = 0 // -0 is 0
	}
	return strconv.FormatFloat(f, 'f', -1, 64), nil
}

// plainDecimal answers s in canonical form when it is a plain decimal, an
// optional sign, digits and an optional fraction: no leading integer zeros,
// no trailing fractional zeros, and no sign on zero.
func plainDecimal(s string) (string, bool) {
	neg := false
	if s != "" && (s[0] == '-' || s[0] == '+') {
		neg = s[0] == '-'
		s = s[1:]
	}
	intPart, frac, _ := strings.Cut(s, ".")
	if intPart+frac == "" || strings.Trim(intPart+frac, "0123456789") != "" {
		return "", false
	}
	intPart = strings.TrimLeft(intPart, "0")
	frac = strings.TrimRight(frac, "0")
	if intPart == "" {
		intPart = "0"
	}
	out := intPart
	if frac != "" {
		out += "." + frac
	}
	if neg && out != "0" {
		out = "-" + out
	}
	return out, true
}

// filterField answers the field of sc whose column is col.
func filterField(sc *domain.Schema, col string) (domain.SchemaField, bool) {
	for _, f := range sc.Fields {
		if !f.System && fieldColumn(f) == col {
			return f, true
		}
	}
	return domain.SchemaField{}, false
}

// filterParam is the placeholder $n as the column col compares it. A decimal
// is bound as its canonical text and cast to the column's own type, so the
// comparison is exact on every dialect. typedFilters has already refused a
// precision or scale out of bounds, so the numbers written into the cast are
// the checked ones.
//
// A number is bound as the text numberFilter answers and, on MySQL and SQL
// Server, cast to the column's DECIMAL(38,10) or NUMERIC(38,10). The
// comparison is then decimal against decimal, and the parameter rounds to
// ten places as a written value does. A parameter the server reads as a
// float compares in float instead, so two stored decimals that round to one
// double both match. The cast is not about the index: SQL Server seeks the
// column with or without it. PostgreSQL types the parameter from the NUMERIC
// column it is compared with.
func filterParam(engine string, sc *domain.Schema, col string, n int) string {
	f, ok := filterField(sc, col)
	if !ok {
		return fmt.Sprintf("$%d", n)
	}
	return fieldParam(engine, f, n)
}

// fieldParam is filterParam for the field f.
func fieldParam(engine string, f domain.SchemaField, n int) string {
	ph := fmt.Sprintf("$%d", n)
	if f.FieldType == "number" {
		switch engine {
		case "mysql":
			return "CAST(" + ph + " AS DECIMAL(38,10))"
		case "mssql":
			return "CAST(" + ph + " AS NUMERIC(38,10))"
		}
		return ph
	}
	if f.FieldType != "decimal" {
		return ph
	}
	p, scale := core.DecimalSpec(f)
	if engine == "mysql" {
		return fmt.Sprintf("CAST(%s AS DECIMAL(%d,%d))", ph, p, scale)
	}
	return fmt.Sprintf("CAST(%s AS NUMERIC(%d,%d))", ph, p, scale)
}

// compareClause answers the predicate that compares col, which holds the field
// f, with params by op: = and <> take one, IN and NOT IN take each.
//
// The value of a text field with options is one of a fixed list, so on MySQL
// and SQL Server it compares by its bytes, the value a count groups by. Their
// collations fold case, and can fold accents and pad with spaces. No index
// holds the bytes, so a match keeps the plain comparison beside them, which
// seeks. Every other field compares as its column does.
func compareClause(engine string, f domain.SchemaField, col, op string, params ...string) string {
	compare := func(col string, params []string) string {
		if op == "IN" || op == "NOT IN" {
			return col + " " + op + " (" + strings.Join(params, ", ") + ")"
		}
		return col + " " + op + " " + params[0]
	}
	plain := compare(col, params)
	bytesType := map[string]string{"mysql": "BINARY", "mssql": "VARBINARY(MAX)"}[engine]
	if bytesType == "" || f.FieldType != "text" || len(f.Options) == 0 {
		return plain
	}
	exact := make([]string, len(params))
	for k, p := range params {
		exact[k] = "CAST(" + p + " AS " + bytesType + ")"
	}
	clause := compare("CAST("+col+" AS "+bytesType+")", exact)
	if op == "=" || op == "IN" {
		return "(" + plain + " AND " + clause + ")"
	}
	return clause
}

// GetByID returns a single row by its UUID primary key, scoped to the
// calling tenant.
//
// A deadlock victim is retried. SQL Server serves READ COMMITTED with shared
// locks unless READ_COMMITTED_SNAPSHOT is on, so an ordinary read of a row a
// concurrent write is touching can be rolled back with error 1205 and reach the
// caller as a 503 on a request that never made it to the row. The read did not
// happen, so running it again is not a duplicate. Postgres and MySQL read from
// a snapshot and rarely take this path, but the retry costs them nothing.
// Inside a caller's transaction the deadlock goes to the caller instead, as
// retryOwnTx says.
func (s *ContentStore) GetByID(ctx context.Context, schemaName string, id uuid.UUID) (*domain.Content, error) {
	var out *domain.Content
	err := retryOwnTx(ctx, "content get", func() error {
		var gerr error
		out, gerr = s.getByIDOnce(ctx, schemaName, id)
		return gerr
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *ContentStore) getByIDOnce(ctx context.Context, schemaName string, id uuid.UUID) (*domain.Content, error) {
	// A read inside a caller's transaction can see writes that have not
	// committed, so it neither reads the cache nor fills it.
	tenantID := tenant.ID(ctx)
	gen := s.gen.Load()
	sc, table, err := s.table(ctx, schemaName)
	if err != nil {
		return nil, fmt.Errorf("content get: resolve table: %w", err)
	}
	if s.itemCache != nil && writeTx(ctx) == nil {
		if cached, ok := s.itemCache.Get(ctx, cacheItemKey(tenantID, sc.Name, id)); ok {
			return cloneContent(cached), nil
		}
	}
	c, err := s.readRow(ctx, sc, schemaName, table, id)
	if err != nil {
		return nil, err
	}
	// Cache write
	if s.itemCache != nil && writeTx(ctx) == nil {
		s.fillItem(ctx, cacheItemKey(tenantID, sc.Name, id), c, gen)
	}
	return c, nil
}

// GetCurrent is GetByID read from the database and never from the item cache,
// for a caller that compares the row's updated_at with one it holds. A cached
// row can be older than the one the caller read, and would refuse a write
// nothing raced.
func (s *ContentStore) GetCurrent(ctx context.Context, schemaName string, id uuid.UUID) (*domain.Content, error) {
	var out *domain.Content
	err := retryOwnTx(ctx, "content get current", func() error {
		sc, table, err := s.table(ctx, schemaName)
		if err != nil {
			return fmt.Errorf("content get: resolve table: %w", err)
		}
		out, err = s.readRow(ctx, sc, schemaName, table, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// readRow reads one live row of the caller's tenant from the database.
func (s *ContentStore) readRow(ctx context.Context, sc *domain.Schema, schemaName, table string, id uuid.UUID) (*domain.Content, error) {
	row, qErr := s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT id, created_at, updated_at,
		       %s
		FROM %s r
		WHERE id = $1 AND tenant_id = $2%s`, dataColumnExpr(s.pool.Engine(), sc, "r"), table, softDeleteWhere(sc)),
		id, tenant.ID(ctx),
	)
	if qErr != nil {
		return nil, fmt.Errorf("content get: %w", qErr)
	}
	c, err := scanFullRow(s.pool.Engine(), row, schemaName, sc)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// draftWhere returns the WHERE fragment that keeps a read to published rows,
// or nothing when the schema has no draft and publish or the caller may read
// drafts. A NULL status reads as published, the way the list filter treats it.
func draftWhere(sc *domain.Schema, alias string, drafts bool) string {
	if drafts || sc == nil || !sc.WithDraftPublish {
		return ""
	}
	return fmt.Sprintf(" AND (%s._status = 'published' OR %s._status IS NULL)", alias, alias)
}

// softDeleteWhere returns an extra WHERE clause fragment when soft-delete is enabled.
func softDeleteWhere(sc *domain.Schema) string {
	if sc != nil && sc.WithSoftDelete {
		return " AND deleted_at IS NULL"
	}
	return ""
}

// Update replaces the provided fields in an existing row.
// The WHERE clause includes AND updated_at = expectedUpdatedAt to prevent
// lost updates in multi-instance deployments. If the row was modified
// by another request since the caller read it, Update returns ErrContentConflict.
//
// A deadlock victim is retried. SQL Server picks one of two contending writers
// and rolls its statement back whole with error 1205, and MySQL and Postgres do
// the same under their own codes. Without a retry that concurrency loss would
// reach the caller as a 503 on a write that never happened. Inside a caller's
// transaction the deadlock goes to the caller instead, as retryOwnTx says.
func (s *ContentStore) Update(ctx context.Context, schemaName string, id uuid.UUID, data map[string]any, expectedUpdatedAt time.Time) (*domain.Content, error) {
	sc, err := s.schema(ctx, schemaName)
	if err != nil {
		return nil, err
	}
	if data, err = s.shape(ctx, sc, data); err != nil {
		return nil, fmt.Errorf("content update: %w", err)
	}
	return s.updateShaped(ctx, schemaName, id, data, expectedUpdatedAt)
}

// updateShaped is Update for data the shaper already answered.
func (s *ContentStore) updateShaped(ctx context.Context, schemaName string, id uuid.UUID, data map[string]any, expectedUpdatedAt time.Time) (*domain.Content, error) {
	var out *domain.Content
	err := retryOwnTx(ctx, "content update", func() error {
		var uerr error
		out, uerr = s.updateOnce(ctx, schemaName, id, data, expectedUpdatedAt)
		return uerr
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// retryOwnTx runs fn under sqlx.RetryOnTxConflict, unless ctx carries a
// transaction a caller opened, which fn joins. A deadlock ends that
// transaction: MySQL and SQL Server roll it back whole, so a statement run
// again would commit on its own outside it, and PostgreSQL refuses every
// statement after it. Only the caller can start its transaction over, so fn
// runs once and the deadlock reaches the caller as it is, which
// sqlx.IsRetryableTxError still recognizes.
func retryOwnTx(ctx context.Context, label string, fn func() error) error {
	if writeTx(ctx) != nil {
		return fn()
	}
	return sqlx.RetryOnTxConflict(ctx, label, fn)
}

// updateOnce runs one attempt of Update. Safe to repeat: a rolled-back
// statement leaves no row changed, and the optimistic updated_at check still
// catches a genuine lost update.
func (s *ContentStore) updateOnce(ctx context.Context, schemaName string, id uuid.UUID, data map[string]any, expectedUpdatedAt time.Time) (*domain.Content, error) {
	sc, table, err := s.table(ctx, schemaName)
	if err != nil {
		return nil, err
	}

	if _, _, err := contentStatus(sc, data); err != nil {
		return nil, fmt.Errorf("content update: %w", err)
	}
	sets, args, err := buildUpdate(sc, data, dialect.Must(s.pool.Engine()))
	if err != nil {
		return nil, fmt.Errorf("content update: %w", err)
	}
	rel, err := s.prepareBodyRelations(ctx, schemaName, sc, data)
	if err != nil {
		return nil, fmt.Errorf("content update: %w", err)
	}
	if len(sets) == 0 && len(rel.links) == 0 {
		// Nothing to write. A has_one or has_many value is still compared, so
		// one that would change the entries pointing back is refused. No UPDATE
		// carries the updated_at check here, so the row is read past the cache
		// and compared.
		read := s.GetByID
		if !expectedUpdatedAt.IsZero() {
			read = s.GetCurrent
		}
		c, err := read(ctx, schemaName, id)
		if err != nil {
			return nil, err
		}
		if !expectedUpdatedAt.IsZero() && !c.UpdatedAt.Equal(expectedUpdatedAt) {
			return nil, ErrContentConflict
		}
		if err := rel.apply(ctx, s, id); err != nil {
			return nil, err
		}
		return c, nil
	}

	var c *domain.Content
	err = s.writeWithRelations(ctx, core.RelationValues(sc.Fields, data), rel, func(ctx context.Context) error {
		var werr error
		if c, werr = s.updateRow(ctx, sc, schemaName, table, id, sets, args, expectedUpdatedAt); werr != nil {
			return werr
		}
		return rel.apply(ctx, s, id)
	})
	if err != nil {
		return nil, err
	}
	s.invalidateSchema(ctx, sc.Name, id)
	return c, nil
}

// nextUpdatedAt is the expression a write to an existing row stamps
// updated_at with. A writer that compares updated_at learns that the row moved
// only when every write leaves a new value. PostgreSQL and MySQL stamp
// microseconds. SQL Server's clocks can stand still for several milliseconds,
// SYSUTCDATETIME() too, so a write in the same tick as the one before it takes
// the stored value plus the 100 ns a DATETIME2(7) resolves.
func nextUpdatedAt(d dialect.Dialect) string {
	now := d.NowFunc()
	if d.Name() != "mssql" {
		return now
	}
	return "CASE WHEN updated_at >= " + now + " THEN DATEADD(NANOSECOND, 100, updated_at) ELSE " + now + " END"
}

// updateRow writes sets to one row of the caller's tenant and reads it back.
func (s *ContentStore) updateRow(ctx context.Context, sc *domain.Schema, schemaName, table string, id uuid.UUID, sets []string, args []any, expectedUpdatedAt time.Time) (*domain.Content, error) {
	d := dialect.Must(s.pool.Engine())
	tenantID := tenant.ID(ctx)

	// Build WHERE clause: always filter by id and tenant. Add the optimistic
	// updated_at check when requested. A row that belongs to another tenant
	// matches nothing and fails the update the same way a stale row does.
	args = append(args, id, tenantID)
	where := fmt.Sprintf("WHERE id = $%d AND tenant_id = $%d", len(args)-1, len(args))
	if !expectedUpdatedAt.IsZero() {
		args = append(args, expectedUpdatedAt)
		where = fmt.Sprintf("WHERE id = $%d AND updated_at = $%d AND tenant_id = $%d", len(args)-2, len(args), len(args)-1)
	}
	// A soft-deleted row is gone for every reader, so an update matches it no
	// more than it matches a removed row.
	if sc.WithSoftDelete {
		where += " AND deleted_at IS NULL"
	}
	// A body that changes only links sets no column, and still moves
	// updated_at, so the entry reads as changed.
	assign := strings.Join(append(sets, "updated_at = "+nextUpdatedAt(d)), ", ")

	if s.pool.Engine() == "postgres" {
		row, qErr := s.pool.QueryRow(ctx,
			fmt.Sprintf(`UPDATE %s AS r SET %s %s RETURNING %s`,
				table, assign, where, writtenRowColumns(s.pool.Engine(), sc)),
			args...,
		)
		if qErr != nil {
			return nil, fmt.Errorf("content update: %w", qErr)
		}
		c, err := scanWrittenRow(s.pool.Engine(), row, schemaName, sc)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrContentConflict
		}
		if err != nil {
			return nil, err
		}
		return c, nil
	}

	// MySQL / MSSQL: UPDATE then SELECT.
	tag, execErr := s.pool.Exec(ctx,
		fmt.Sprintf(`UPDATE %s SET %s %s`, table, assign, where),
		args...,
	)
	if execErr != nil {
		return nil, fmt.Errorf("content update: %w", execErr)
	}
	n, err := tag.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("content update: rows affected: %w", err)
	}
	if n == 0 {
		return nil, ErrContentConflict
	}
	row, qErr := s.pool.QueryRow(ctx, writtenRowSelect(s.pool.Engine(), sc, table), id, tenantID)
	if qErr != nil {
		return nil, fmt.Errorf("content update select: %w", qErr)
	}
	c, err := scanWrittenRow(s.pool.Engine(), row, schemaName, sc)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("content update select: %w", err)
	}
	return c, nil
}

// Delete removes a row by UUID, scoped to the calling tenant. When the schema
// has WithSoftDelete enabled, the row is soft-deleted (deleted_at = NOW())
// instead of physically removed.
func (s *ContentStore) Delete(ctx context.Context, schemaName string, id uuid.UUID) error {
	sc, table, err := s.table(ctx, schemaName)
	if err != nil {
		return fmt.Errorf("delete %s: %w", schemaName, err)
	}
	tenantID := tenant.ID(ctx)
	var n int64
	switch {
	case sc.WithSoftDelete:
		d := dialect.Must(s.pool.Engine())
		tag, execErr := s.pool.Exec(ctx,
			fmt.Sprintf(`UPDATE %s SET deleted_at = `+d.NowFunc()+` WHERE id = $1 AND deleted_at IS NULL AND tenant_id = $2`, table), id, tenantID)
		if execErr != nil {
			return fmt.Errorf("soft-delete from %s: %w", table, execErr)
		}
		n, _ = tag.RowsAffected() // err suppressed: pgx always reports 0 for unsupported, not an error
	case s.pool.Engine() == "mssql":
		var derr error
		n, derr = s.deleteApplyingActions(ctx, schemaName, id)
		if derr != nil {
			return derr
		}
	default:
		tag, execErr := s.pool.Exec(ctx,
			fmt.Sprintf(`DELETE FROM %s WHERE id = $1 AND tenant_id = $2`, table), id, tenantID)
		if execErr != nil {
			return fmt.Errorf("delete from %s: %w", table, execErr)
		}
		n, _ = tag.RowsAffected() // err suppressed: pgx always reports 0 for unsupported, not an error
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	// The foreign keys pointing at the row delete or clear rows of other
	// types, so every cached item of the tenant goes.
	s.invalidateTenant(ctx, sc.Name, id)
	return nil
}

// deleteApplyingActions deletes a row and performs the referential actions
// its foreign keys would have performed on the other two dialects.
//
// SQL Server refuses a foreign key that gives one table a second cascading
// path to another, so on that dialect every generated key is declared with
// no action and the actions live here: pivot rows naming the row go, rows of
// a required belongs_to go with it, rows of an optional one lose the key. It
// runs in one transaction, so a failure part-way leaves nothing half done,
// and it walks the tenant's schema list rather than the catalog because the
// action to take is a property of the field, not of the constraint.
func (s *ContentStore) deleteApplyingActions(ctx context.Context, schemaName string, id uuid.UUID) (int64, error) {
	schemas, err := s.schemas.List(ctx)
	if err != nil {
		return 0, fmt.Errorf("delete %s: list schemas: %w", schemaName, err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("delete %s: begin tx: %w", schemaName, err)
	}
	defer tx.Rollback() //nolint:errcheck // deferred rollback. Commit result takes precedence

	w := &actionWalker{store: s, ctx: ctx, tx: tx, engine: s.pool.Engine(), tenantID: tenant.ID(ctx), schemas: schemas, seen: map[string]bool{}}
	n, err := w.delete(schemaName, id)
	if err != nil {
		return 0, err
	}
	if err := startCommit(ctx); err != nil {
		return 0, fmt.Errorf("delete %s: %w", schemaName, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("delete %s: commit: %w", schemaName, err)
	}
	// Rows of other schemas changed too, and which ones is not known here by
	// id, so the item cache keeps them until the TTL and the list cache is
	// flushed whole by the caller's own invalidation.
	return n, nil
}

// actionWalker carries the transaction and the tenant's schemas through the
// recursive delete. seen guards a cycle of required belongs_to fields, which
// the database would refuse to create but the schema list can still describe.
type actionWalker struct {
	store    *ContentStore
	ctx      context.Context
	tx       *sql.Tx
	engine   string
	tenantID string
	schemas  []*domain.Schema
	seen     map[string]bool
}

func (w *actionWalker) exec(q string, args ...any) (int64, error) {
	q, args = rewritePlaceholders(q, w.engine, args)
	tag, err := w.tx.ExecContext(w.ctx, q, args...)
	if err != nil {
		return 0, err
	}
	n, _ := tag.RowsAffected()
	return n, nil
}

// childPlan has SQL Server plan the search for the entries that require a
// deleted one for the average entry. The plan it kept for an entry with
// 200,000 of them scanned the table for every later delete, 19 ms at 400,000
// rows, not 0.5. A cascade runs the search once for each child, so it keeps
// one plan rather than compiling each time.
const childPlan = " OPTION (OPTIMIZE FOR UNKNOWN)"

func (w *actionWalker) delete(schemaName string, id uuid.UUID) (int64, error) {
	// A relation, and on SQL Server a caller, can spell a type in another case
	// than its definition does. The table is one all the same.
	ownTable := domain.TableName(schemaName)
	key := ownTable + "/" + id.String()
	if w.seen[key] {
		return 0, nil
	}
	w.seen[key] = true

	ownCol := strings.TrimPrefix(ownTable, "_") + "_id"
	for _, sc := range w.schemas {
		for _, f := range sc.Fields {
			if f.FieldType != "relation" || f.RelationTo == "" {
				continue
			}
			switch f.RelationType {
			case domain.RelBelongsTo, "":
				if domain.TableName(f.RelationTo) != ownTable {
					continue
				}
				fk := domain.FKColumn(f.Name, f.RelationFKName)
				table := w.store.qualify(domain.TableName(sc.Name))
				if !f.Required {
					if _, err := w.exec(fmt.Sprintf(`UPDATE %s SET %s = NULL WHERE %s = $1 AND tenant_id = $2`, table, fk, fk), id, w.tenantID); err != nil {
						return 0, fmt.Errorf("delete %s: clear %s.%s: %w", schemaName, sc.Name, fk, err)
					}
					continue
				}
				children, err := w.ids(fmt.Sprintf(`SELECT id FROM %s WHERE %s = $1 AND tenant_id = $2%s`, table, fk, childPlan), id, w.tenantID)
				if err != nil {
					return 0, fmt.Errorf("delete %s: find %s rows: %w", schemaName, sc.Name, err)
				}
				for _, child := range children {
					if _, err := w.delete(sc.Name, child); err != nil {
						return 0, err
					}
				}
			case domain.RelManyToMany:
				pivot, err := w.store.pivotTable(w.ctx, sc.Name, f)
				if err != nil {
					return 0, fmt.Errorf("delete %s: %w", schemaName, err)
				}
				pivot = w.store.qualify(pivot)
				for _, side := range []string{sc.Name, f.RelationTo} {
					if domain.TableName(side) != ownTable {
						continue
					}
					if _, err := w.exec(fmt.Sprintf(`DELETE FROM %s WHERE %s = $1 AND tenant_id = $2`, pivot, ownCol), id, w.tenantID); err != nil {
						return 0, fmt.Errorf("delete %s: clear pivot %s: %w", schemaName, pivot, err)
					}
				}
			}
		}
	}

	table := w.store.qualify(ownTable)
	n, err := w.exec(fmt.Sprintf(`DELETE FROM %s WHERE id = $1 AND tenant_id = $2`, table), id, w.tenantID)
	if err != nil {
		return 0, fmt.Errorf("delete from %s: %w", table, err)
	}
	return n, nil
}

func (w *actionWalker) ids(q string, args ...any) ([]uuid.UUID, error) {
	q, args = rewritePlaceholders(q, w.engine, args)
	rows, err := w.tx.QueryContext(w.ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(scanUUID(w.engine, &id)); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ListCursor returns up to limit rows from the collection table using
// cursor-based (keyset) pagination for efficient large-dataset traversal.
// cursor is the UUID of the last seen row. Pass "" for the first page.
// Rows are returned in ascending id order.
//
// A soft-deleted row is never served. An unpublished row is served only when
// drafts is true, which the caller decides from who is asking: this list has
// no filter, so it cannot follow the offset list's default of published
// unless a status is named.
func (s *ContentStore) ListCursor(ctx context.Context, schemaName string, cursor string, limit int, drafts bool) ([]*domain.Content, error) {
	return s.ListCursorSorted(ctx, schemaName, cursor, limit, drafts, ListSort{}, everyRow)
}

// ListCursorSorted is ListCursor in the order sort names, or in id order
// when it names none. The cursor stays the id of the last row served, and the
// next page compares against that row's stored value, read under the
// caller's tenant, so no value travels through the client. A cursor that
// names no row of the tenant is domain.ErrBadRequest: an empty page would
// read as the end of the list. Only the rows reach covers are listed, and a
// cursor outside it names no row.
func (s *ContentStore) ListCursorSorted(ctx context.Context, schemaName string, cursor string, limit int, drafts bool, sort ListSort, reach core.RowReach) ([]*domain.Content, error) {
	sc, table, err := s.table(ctx, schemaName)
	if err != nil {
		return nil, err
	}
	if sort.Column != "" {
		return s.listCursorSorted(ctx, sc, table, cursor, limit, drafts, sort, reach)
	}
	if limit <= 0 || limit > 1000 {
		limit = 20
	}

	engine := s.pool.Engine()
	dataExpr := dataColumnExpr(engine, sc, "r")
	limitClause := "LIMIT $1"
	if engine == "mssql" {
		// The kept plan of a tenant with few rows looks each up and sorts them,
		// so one with 400,000 rows took 3.9 s a page. Its own takes 2 ms.
		limitClause = "OFFSET 0 ROWS FETCH NEXT $1 ROWS ONLY" + ownPlan(engine, "")
	}
	tenantID := tenant.ID(ctx)
	visible := softDeleteWhere(sc) + draftWhere(sc, "r", drafts)

	var (
		query string
		args  []any
	)
	if cursor == "" {
		reached, bound := s.listReachWhere(ctx, reach, table, 3)
		query = fmt.Sprintf(`
			SELECT id, created_at, updated_at,
			       %s
			FROM %s r
			WHERE tenant_id = $2%s
			ORDER BY id ASC
			%s`, dataExpr, table, visible+reached, limitClause)
		args = append([]any{limit, tenantID}, bound...)
	} else {
		cursorID, parseErr := uuid.Parse(cursor)
		if parseErr != nil {
			return nil, fmt.Errorf("invalid cursor: %w", parseErr)
		}
		reached, bound := s.listReachWhere(ctx, reach, table, 4)
		query = fmt.Sprintf(`
			SELECT id, created_at, updated_at,
			       %s
			FROM %s r
			WHERE id > $2 AND tenant_id = $3%s
			ORDER BY id ASC
			%s`, dataExpr, table, visible+reached, limitClause)
		args = append([]any{limit, cursorID, tenantID}, bound...)
	}

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list cursor %s: %w", table, err)
	}
	defer rows.Close()

	items := make([]*domain.Content, 0)
	for rows.Next() {
		c, scanErr := scanFullRow(s.pool.Engine(), rows, schemaName, sc)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, c)
	}
	return items, rows.Err()
}

// BulkInsert inserts multiple rows in a single transaction, in multi-row
// statements rather than one per row (see insertBatch).
// Returns the inserted records. If any row fails the whole batch is rolled back.
// A relation in any row that names no row of the caller's tenant refuses the
// whole batch before a row is written.
func (s *ContentStore) BulkInsert(ctx context.Context, schemaName string, items []map[string]any) ([]*domain.Content, error) {
	sc, table, err := s.table(ctx, schemaName)
	if err != nil {
		return nil, err
	}

	shaped := make([]map[string]any, len(items))
	for i, data := range items {
		if shaped[i], err = s.shape(ctx, sc, data); err != nil {
			return nil, fmt.Errorf("bulk insert: item %d: %w", i, err)
		}
	}
	items = shaped

	var values []core.RelationValue
	rels := make([]bodyRelations, len(items))
	for i, data := range items {
		if _, _, err := contentStatus(sc, data); err != nil {
			return nil, fmt.Errorf("bulk insert: %w", err)
		}
		values = append(values, insertRelationValues(sc, data)...)
		if rels[i], err = s.prepareBodyRelations(ctx, schemaName, sc, data); err != nil {
			return nil, fmt.Errorf("bulk insert: item %d: %w", i, err)
		}
	}

	var results []*domain.Content
	err = s.inTransactionChecked(ctx, values, func(ctx context.Context) error {
		// Bound after the relation check, as each row was before, so a batch
		// that fails both answers the relation refusal.
		batch, err := newBulkBatch(ctx, s.pool.Engine(), sc, items)
		if err != nil {
			return err
		}
		written, err := s.insertBatch(ctx, sc, schemaName, table, batch)
		if err != nil {
			return err
		}
		results = make([]*domain.Content, len(items))
		for i, id := range batch.ids {
			c, ok := written[id]
			if !ok {
				return fmt.Errorf("bulk insert row %d: not read back", i)
			}
			if err := rels[i].apply(ctx, s, id); err != nil {
				return err
			}
			results[i] = c
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The new ids are in no item cache, so the flush is for the lists, which
	// would otherwise serve the rows from before the batch until they expire.
	s.invalidateSchema(ctx, sc.Name, uuid.Nil)
	return results, nil
}

// SetStatus updates the _status column of a content row and answers the
// status it replaced, nil for a row that had none. The status is one of
// draft, published and archived, and the schema must have draft and publish
// enabled, or there is no column to write. Both are refused as
// domain.ErrValidation before any SQL runs, so a caller that passes a value
// through from a plugin or a request cannot store one the read filters never
// match. A row the tenant does not have is domain.ErrNotFound.
//
// The row is locked before its status is read, so of two calls at once the
// second answers the status the first one wrote.
func (s *ContentStore) SetStatus(ctx context.Context, schemaName string, id uuid.UUID, status string) (any, error) {
	if !core.ValidContentStatus(status) {
		return nil, fmt.Errorf("set status %s: %w: unknown status %q", schemaName, domain.ErrValidation, status)
	}
	sc, table, err := s.table(ctx, schemaName)
	if err != nil {
		return nil, fmt.Errorf("set status %s: %w", schemaName, err)
	}
	if !sc.WithDraftPublish {
		return nil, fmt.Errorf("set status %s: %w: content type has no draft and publish", schemaName, domain.ErrValidation)
	}
	d := dialect.Must(s.pool.Engine())
	from, lock := table, " FOR UPDATE"
	if d.Name() == "mssql" {
		from, lock = table+" WITH (UPDLOCK, ROWLOCK)", ""
	}
	var replaced sql.NullString
	err = retryOwnTx(ctx, "content set status", func() error {
		return WriteInTransaction(ctx, s.pool, func(ctx context.Context) error {
			row, err := s.pool.QueryRow(ctx,
				`SELECT _status FROM `+from+` WHERE id = $1 AND tenant_id = $2`+lock, id, tenant.ID(ctx))
			if err != nil {
				return err
			}
			if err := row.Scan(&replaced); err != nil {
				return err
			}
			_, err = s.pool.Exec(ctx,
				`UPDATE `+table+` SET _status = $1, updated_at = `+nextUpdatedAt(d)+` WHERE id = $2 AND tenant_id = $3`,
				status, id, tenant.ID(ctx))
			return err
		})
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("set status %s/%s: %w", schemaName, id, err)
	}
	s.invalidateSchema(ctx, sc.Name, id)
	if !replaced.Valid {
		return nil, nil
	}
	return replaced.String, nil
}

// jsonColumn scans a JSON-valued column that a driver may return as either
// []byte (PostgreSQL to_jsonb, MySQL JSON_OBJECT) or string (MSSQL FOR JSON /
// NVARCHAR), normalizing both to json.RawMessage.
type jsonColumn struct{ raw json.RawMessage }

func (j *jsonColumn) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		j.raw = nil
	case []byte:
		j.raw = append(json.RawMessage(nil), v...)
	case string:
		j.raw = json.RawMessage(v)
	default:
		return fmt.Errorf("jsonColumn: unsupported scan type %T", src)
	}
	return nil
}

// scanFullRow scans a row that returns (id, created_at, updated_at, data::jsonb).
func scanFullRow(engine string, row interface{ Scan(...any) error }, schemaName string, sc *domain.Schema) (*domain.Content, error) {
	c, _, err := scanSizedRow(engine, row, schemaName, sc)
	return c, err
}

// scanSizedRow is scanFullRow that also reports the bytes the database
// answered the row's data in, which the populate walk holds to its bound.
func scanSizedRow(engine string, row interface{ Scan(...any) error }, schemaName string, sc *domain.Schema) (*domain.Content, int, error) {
	c := &domain.Content{SchemaName: schemaName}
	var rawData jsonColumn
	if err := row.Scan(scanUUID(engine, &c.ID), &c.CreatedAt, &c.UpdatedAt, &rawData); err != nil {
		return nil, 0, fmt.Errorf("scan content row: %w", err)
	}
	if len(rawData.raw) > 0 {
		if err := json.Unmarshal(rawData.raw, &c.Data); err != nil {
			return nil, 0, fmt.Errorf("unmarshal content data: %w", err)
		}
	}
	if c.Data == nil {
		c.Data = make(map[string]any)
	}
	normalizeContentData(engine, sc, c.Data)
	return c, len(rawData.raw), nil
}

// contentTimeLayout is how a datetime reads on every dialect. It is the form
// PostgreSQL's to_jsonb gives a TIMESTAMPTZ in a UTC session: an explicit
// +00:00 offset and at most microseconds, trailing zeros dropped.
const contentTimeLayout = "2006-01-02T15:04:05.999999-07:00"

// storedTimeLayouts are the forms a datetime column reaches the data object
// in. MySQL's JSON_OBJECT writes DATETIME(6) with a space and no offset, and
// SQL Server's FOR JSON writes DATETIME2 with a T and no offset. Both columns
// hold UTC, because every write binds the value in UTC.
var storedTimeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
}

// normalizeContentData gives every field the JSON type PostgreSQL reads it
// as, from the schema definition, so an entry reads the same on every
// dialect. MySQL builds the data object with JSON_OBJECT, which knows a
// TINYINT(1) only as a number and a DATETIME only as text. SQL Server's FOR
// JSON writes a json field's NVARCHAR as an escaped string and a
// UNIQUEIDENTIFIER in upper case.
func normalizeContentData(engine string, sc *domain.Schema, data map[string]any) {
	if sc == nil {
		return
	}
	for _, f := range sc.Fields {
		if f.System || isVirtualRelationField(f) {
			continue
		}
		col := fieldColumn(f)
		v, ok := data[col]
		if !ok || v == nil {
			continue
		}
		switch f.FieldType {
		case "boolean":
			if n, isNum := v.(float64); isNum {
				data[col] = n != 0
			}
		case "datetime":
			data[col] = normalizeContentTime(v)
		case "integer":
			// Read as text, so a value past 2^53 reaches here unrounded.
			if str, isStr := v.(string); isStr {
				if n, err := strconv.ParseInt(str, 10, 64); err == nil {
					data[col] = n
				}
			}
		case "json":
			if str, isStr := v.(string); isStr && engine == "mssql" {
				var decoded any
				if json.Unmarshal([]byte(str), &decoded) == nil {
					data[col] = decoded
				}
			}
		case "uid", "relation":
			if str, isStr := v.(string); isStr && engine == "mssql" {
				data[col] = strings.ToLower(str)
			}
		case "rich_text":
			data[col] = core.RichTextValue(f, v)
		}
	}
	if sc.WithSoftDelete {
		if v, ok := data["deleted_at"]; ok && v != nil {
			data["deleted_at"] = normalizeContentTime(v)
		}
	}
	if owner, isStr := data[core.ContentOwnerKey].(string); isStr && sc.WithOwner && engine == "mssql" {
		data[core.ContentOwnerKey] = strings.ToLower(owner)
	}
	if org, isStr := data[core.ContentOrgKey].(string); isStr && sc.WithOrganization && engine == "mssql" {
		data[core.ContentOrgKey] = strings.ToLower(org)
	}
}

// writtenTimeLayouts are the forms a caller may send a datetime in. The
// first carries its offset. The rest carry none and are read as UTC.
var writtenTimeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04",
	"2006-01-02",
}

// ParseContentTime reads a datetime a caller sent, in UTC, in any of the
// forms a write accepts.
func ParseContentTime(s string) (time.Time, bool) {
	for _, layout := range writtenTimeLayouts {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// writtenClockLayouts are the forms of the time of day a date may be sent
// with, after its T or its space.
var writtenClockLayouts = []string{"15:04:05Z07:00", "15:04:05", "15:04Z07:00", "15:04"}

// writtenDay is the calendar day a caller wrote for a date, without the time
// and the offset it may carry. PostgreSQL and SQL Server take that day from
// the text by themselves. MySQL moves a value with an offset into the
// session's zone first, so near midnight it would store the day before or
// after. Text that is no date is returned as it came, for the database to
// refuse.
func writtenDay(s string) string {
	if len(s) <= len(time.DateOnly) {
		return s
	}
	day, clock := s[:len(time.DateOnly)], s[len(time.DateOnly):]
	if _, err := time.Parse(time.DateOnly, day); err != nil || (clock[0] != 'T' && clock[0] != ' ') {
		return s
	}
	for _, layout := range writtenClockLayouts {
		if _, err := time.Parse(layout, clock[1:]); err == nil {
			return day
		}
	}
	return s
}

// normalizeContentTime rewrites a stored datetime into contentTimeLayout. A
// value in no known form is returned as it came, since dropping it would lose
// data the caller can still read.
func normalizeContentTime(v any) any {
	str, ok := v.(string)
	if !ok {
		return v
	}
	for _, layout := range storedTimeLayouts {
		if t, err := time.Parse(layout, str); err == nil {
			return t.UTC().Format(contentTimeLayout)
		}
	}
	return v
}

// dataColumnExpr returns the SQL expression that extracts user-defined columns
// as a JSON value, aliased as "data". Every dialect builds it from the schema
// field list, never from the row: a removed field keeps its column until the
// drop is applied, and the definition is what a reader is served.
// Column-name references are dialect-quoted (backticks/brackets/double-quotes)
// via QuoteIdentifier so reserved-word field names (order, group, key, etc.)
// do not cause syntax errors.
func dataColumnExpr(engine string, sc *domain.Schema, alias string) string {
	d := dialect.Must(engine)
	qi := d.QuoteIdentifier
	cols := make([]string, 0, len(sc.Fields)+4)
	// asText marks the integer and decimal columns, read as the database's
	// text. to_jsonb and FOR JSON write a BIGINT as a JSON number, which the
	// decode rounds past 2^53, and MySQL's JSON_OBJECT writes a DECIMAL with
	// no fixed scale. The text of a decimal with a declared scale is the same
	// on all three.
	var asText []bool
	for _, f := range sc.Fields {
		if f.System {
			continue
		}
		// Virtual relations (has_one, has_many, many_to_many) hold no column
		// on this table to reference.
		if f.FieldType == "relation" &&
			(f.RelationType == domain.RelHasOne || f.RelationType == domain.RelHasMany || f.RelationType == domain.RelManyToMany) {
			continue
		}
		if f.FieldType == "integer" || f.FieldType == "decimal" {
			if asText == nil {
				asText = make([]bool, len(cols), len(sc.Fields))
			}
			asText = append(asText, true)
		} else if asText != nil {
			asText = append(asText, false)
		}
		cols = append(cols, fieldColumn(f))
	}
	// ref is the column as the projection reads it.
	ref := func(i int, col string) string {
		if i >= len(asText) || !asText[i] {
			return alias + "." + qi(col)
		}
		switch engine {
		case "postgres":
			return "CAST(" + alias + "." + qi(col) + " AS TEXT)"
		case "mssql":
			return "CONVERT(NVARCHAR(40), " + alias + "." + qi(col) + ")"
		default:
			return "CAST(" + alias + "." + qi(col) + " AS CHAR)"
		}
	}
	// Include optional system-managed columns.
	if sc.WithSoftDelete {
		cols = append(cols, "deleted_at")
	}
	if sc.WithDraftPublish {
		cols = append(cols, "_status")
	}
	if sc.WithLocalization {
		cols = append(cols, "_locale")
	}
	if sc.WithOwner {
		cols = append(cols, core.ContentOwnerKey)
	}
	if sc.WithOrganization {
		cols = append(cols, core.ContentOrgKey)
	}

	if engine == "postgres" {
		// jsonb_build_object takes at most 50 pairs, so the row is projected
		// through a subquery whose column names become the keys. A bare d
		// would resolve to a column named d, a field or a foreign key, before
		// the subquery's row, so the row is written d.*.
		if len(cols) == 0 {
			return "'{}'::jsonb AS data"
		}
		sel := make([]string, len(cols))
		for i, col := range cols {
			sel[i] = ref(i, col) + " AS " + qi(col)
		}
		return "(SELECT to_jsonb(d.*) FROM (SELECT " + strings.Join(sel, ", ") + ") d) AS data"
	}

	if engine == "mssql" {
		// Azure SQL Edge and SQL Server < 2022 do not support JSON_OBJECT. Build the
		// JSON object with a correlated FOR JSON PATH subquery instead. The column
		// alias becomes the JSON key, and INCLUDE_NULL_VALUES matches JSON_OBJECT's
		// semantics of emitting a key even when the value is NULL.
		if len(cols) == 0 {
			return "'{}' AS data"
		}
		sel := make([]string, len(cols))
		for i, col := range cols {
			sel[i] = ref(i, col) + " AS " + qi(col)
		}
		return "(SELECT " + strings.Join(sel, ", ") +
			" FOR JSON PATH, WITHOUT_ARRAY_WRAPPER, INCLUDE_NULL_VALUES) AS data"
	}

	// MySQL: JSON_OBJECT('col', alias.`col`, ...).
	if len(cols) == 0 {
		return "JSON_OBJECT() AS data"
	}
	parts := make([]string, 0, len(cols)*2)
	for i, col := range cols {
		parts = append(parts, fmt.Sprintf("'%s'", col), ref(i, col))
	}
	return "JSON_OBJECT(" + strings.Join(parts, ", ") + ") AS data"
}

// writtenRowColumns is the projection a write reads back: the system columns
// and the data object the read path builds, with the row aliased r. A write
// answers with the row as GET returns it, so a relation sits under its column
// name, a default the caller omitted is present, and a value has the type the
// column gave it. Echoing the caller's map instead would show a subscriber to
// after_create a relation under its field name and the id as raw bytes, while
// the read API shows the column and a string.
func writtenRowColumns(engine string, sc *domain.Schema) string {
	return "id, created_at, updated_at, " + dataColumnExpr(engine, sc, "r")
}

// writtenRowSelect reads the row a write just produced on the dialects that
// have no RETURNING.
func writtenRowSelect(engine string, sc *domain.Schema, table string) string {
	return fmt.Sprintf(`SELECT %s FROM %s r WHERE id = $1 AND tenant_id = $2`, writtenRowColumns(engine, sc), table)
}

// scanWrittenRow scans the projection writtenRowColumns names and stamps the
// id into Data as the string the read API and every event carry.
func scanWrittenRow(engine string, row interface{ Scan(...any) error }, schemaName string, sc *domain.Schema) (*domain.Content, error) {
	c, err := scanFullRow(engine, row, schemaName, sc)
	if err != nil {
		return nil, err
	}
	c.Data["id"] = c.ID.String()
	return c, nil
}

// contentStatus returns the publication status a write carries in the
// _status key, and whether it carries one. Only a schema with draft and
// publish has the column. On any other schema the key is ignored, because a
// projection sends the status whatever the schema it writes into. A value the
// read filters never match is domain.ErrValidation, so the row cannot be
// stored in a state no read path can classify.
func contentStatus(sc *domain.Schema, data map[string]any) (string, bool, error) {
	if !sc.WithDraftPublish {
		return "", false, nil
	}
	v, ok := data["_status"]
	if !ok || v == nil {
		return "", false, nil
	}
	status, isString := v.(string)
	if !isString || !core.ValidContentStatus(status) {
		return "", false, fmt.Errorf("%w: unknown status %v", domain.ErrValidation, v)
	}
	return status, true, nil
}

// buildInsert returns column names and argument values for an INSERT, using
// the schema-defined non-system fields present in data and _status when the
// schema has draft and publish. Callers check the status with contentStatus
// first, which is where an invalid one is refused.
// Column names come from the schema definition (server-controlled, never
// from user input), so no SQL injection surface exists here.
// For belongs_to relation fields the physical column is {name}_id. Data is
// keyed by either the logical name or the FK column name (both accepted).
// Column names are quoted via d.QuoteIdentifier for dialect safety. A value
// bindContentValue refuses is domain.ErrValidation naming its field.
func buildInsert(sc *domain.Schema, data map[string]any, d dialect.Dialect) (cols []string, args []any, err error) {
	qi := d.QuoteIdentifier
	for _, f := range sc.Fields {
		if f.System || isVirtualRelationField(f) {
			// A has_one, has_many or many_to_many keeps nothing on this table.
			// A value sent under its name would become a column in the INSERT
			// that does not exist and fail the whole write.
			continue
		}
		col := fieldColumn(f)
		// Accept either the logical field name or the physical column name as key.
		v, ok := data[col]
		if !ok {
			v, ok = data[f.Name]
		}
		if !ok {
			// The DDL generator emits no DEFAULT clause, so a declared default
			// is applied here, or a field relying on one would store NULL. It
			// is applied here rather than in the DDL because MySQL cannot
			// carry a literal DEFAULT on the TEXT column that a text field
			// becomes, which is the common case.
			//
			// Both inserts reach this function, so a create through the public
			// route and an admin write projected into the same table agree.
			if f.Default == nil {
				continue
			}
			v = f.Default
		}
		bound, err := bindContentValue(d.Name(), f, v)
		if err != nil {
			return nil, nil, err
		}
		cols = append(cols, qi(col))
		args = append(args, bound)
	}
	// _status is a system column, so the field loop never sees it. Without
	// this the column takes its default of published, and a write that asked
	// for a draft makes the entry public.
	if status, ok, _ := contentStatus(sc, data); ok {
		cols = append(cols, qi("_status"))
		args = append(args, status)
	}
	return cols, args, nil
}

// buildUpdate returns SET clauses and argument values for an UPDATE.
// Column names are quoted via d.QuoteIdentifier for dialect safety. A value
// bindContentValue refuses is domain.ErrValidation naming its field.
func buildUpdate(sc *domain.Schema, data map[string]any, d dialect.Dialect) (sets []string, args []any, err error) {
	qi := d.QuoteIdentifier
	i := 1
	for _, f := range sc.Fields {
		if f.System || isVirtualRelationField(f) {
			continue
		}
		col := fieldColumn(f)
		v, ok := data[col]
		if !ok {
			v, ok = data[f.Name]
		}
		if ok {
			bound, err := bindContentValue(d.Name(), f, v)
			if err != nil {
				return nil, nil, err
			}
			sets = append(sets, fmt.Sprintf("%s = $%d", qi(col), i))
			args = append(args, bound)
			i++
		}
	}
	if status, ok, _ := contentStatus(sc, data); ok {
		sets = append(sets, fmt.Sprintf("%s = $%d", qi("_status"), i))
		args = append(args, status)
	}
	return sets, args, nil
}

// bindContentValue prepares a user-supplied field value for binding on engine.
//
// A value that came out of encoding/json as a composite (map[string]any for a
// nested object, []any for a list) cannot be bound by any driver as-is. pgx
// encodes both into jsonb by itself. The MySQL and MSSQL drivers take scalars
// only and reject a map outright, so content that saves on Postgres would fail
// on the other two with "unsupported type map[string]interface {}".
// Re-encoding gives all three the same bytes.
//
// Only those two shapes are converted. A typed slice such as []string is
// something the caller built deliberately, and pgx binds it to a Postgres
// array. Encoding it as JSON would break that. Text and raw bytes pass through
// as JSON already, or as an encoding the caller chose.
//
// An integer is bound as an int64 and a decimal as its canonical text, which
// each database converts into the column exactly, whichever producer wrote it.
// A value that is not exact for its field is refused with domain.ErrValidation
// rather than handed to the database: PostgreSQL and SQL Server round extra
// fractional digits and MySQL rounds them with only a note.
//
// A number is bound as its text on SQL Server, which mssqlNumber explains, and
// as it came on the other two, which keep the digits of a float64 as sent.
//
// An empty string is bound as NULL in a field domain.EmptyIsNull names.
func bindContentValue(engine string, f domain.SchemaField, v any) (any, error) {
	if v == "" && domain.EmptyIsNull(f) {
		return nil, nil
	}
	if v != nil {
		switch f.FieldType {
		case "integer":
			n, err := core.IntegerValue(v)
			if err != nil {
				return nil, fmt.Errorf("%w: field %q: %w", domain.ErrValidation, f.Name, err)
			}
			return n, nil
		case "decimal":
			p, sc := core.DecimalSpec(f)
			text, err := core.DecimalValue(v, p, sc)
			if err != nil {
				return nil, fmt.Errorf("%w: field %q: %w", domain.ErrValidation, f.Name, err)
			}
			return text, nil
		case "number":
			if engine == "mssql" {
				text, err := mssqlNumber(v)
				if err != nil {
					return nil, fmt.Errorf("%w: field %q: %w", domain.ErrValidation, f.Name, err)
				}
				return text, nil
			}
		}
	}
	// A datetime is bound as a time in UTC rather than as the caller's text.
	// MySQL refuses an RFC 3339 value with a Z or an offset in a DATETIME
	// column, and neither MySQL's DATETIME nor SQL Server's DATETIME2 keeps
	// an offset, so the read path takes what they hold to be UTC. Text with
	// no offset is read as UTC on every dialect. Bound as text, PostgreSQL
	// would have read it in the session's zone and the other two as the
	// wall clock, so one value would have meant three instants.
	if str, ok := v.(string); ok && f.FieldType == "datetime" {
		if t, ok := ParseContentTime(str); ok {
			return t, nil
		}
		return v, nil
	}
	if f.FieldType == "date" {
		switch d := v.(type) {
		case string:
			return writtenDay(d), nil
		case time.Time:
			return d.Format(time.DateOnly), nil
		}
	}
	switch v.(type) {
	case map[string]any, []any:
	default:
		return v, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return v, nil
	}
	return string(b), nil
}

// mssqlNumber answers the text SQL Server is sent for v in a number column.
// The server turns a float64 into the decimal of its binary value and would
// keep 123456789.1229999959 for 123456789.123. Text is a plain decimal, with
// spaces around it or none, and any other is core.ErrNumericForm. A number that rounds
// to zero in the column is 0, because the server keeps the sign of a text and
// a unique field would then hold two zeros.
func mssqlNumber(v any) (string, error) {
	text, isText := v.(string)
	if isText {
		plain, ok := plainDecimal(strings.Trim(text, " "))
		if !ok {
			return "", fmt.Errorf("%w: %q", core.ErrNumericForm, text)
		}
		text = plain
	} else {
		var err error
		if text, err = numberFilter(v); err != nil {
			return "", err
		}
	}
	if strings.HasPrefix(text, "-0.0000000000") && text < "-0.00000000005" {
		return "0", nil
	}
	return text, nil
}

// fieldColumn returns the physical DB column name for a schema field.
// For belongs_to relation fields this is {name}_id (the FK column).
// For all other field types it equals f.Name.
func fieldColumn(f domain.SchemaField) string {
	if f.FieldType == "relation" && (f.RelationType == domain.RelBelongsTo || f.RelationType == "") {
		return domain.FKColumn(f.Name, f.RelationFKName)
	}
	return f.Name
}

func placeholders(n int) string {
	p := make([]string, n)
	for i := range p {
		p[i] = fmt.Sprintf("$%d", i+1)
	}
	return strings.Join(p, ", ")
}

// isVirtualRelationField reports whether a relation field stores nothing in
// the row. Only belongs_to keeps a foreign key column, so the other three
// kinds are read through the other side or a pivot table and have no column
// here to select or write.
func isVirtualRelationField(f domain.SchemaField) bool {
	if f.FieldType != "relation" {
		return false
	}
	switch f.RelationType {
	case domain.RelHasOne, domain.RelHasMany, domain.RelManyToMany:
		return true
	}
	return false
}
