package db

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/db/dialect"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// everyRow is the reach of a caller no row rule binds.
var everyRow = core.RowReach{All: true}

// reachWhere returns the WHERE fragment that keeps a read of the row alias to
// the rows reach covers, its first placeholder numbered n, and the values it
// binds. It joins the tenant predicate and never replaces it. A reach that
// covers nothing is a predicate no row meets. A row with no owner holds a
// NULL, which equals no account.
//
// One reach binds the same values under every alias, so a statement that
// needs the fragment twice passes the same n and the values once.
func (s *ContentStore) reachWhere(ctx context.Context, reach core.RowReach, alias string, n int) (string, []any) {
	if reach.All {
		return "", nil
	}
	qi := dialect.Must(s.pool.Engine()).QuoteIdentifier
	var (
		terms []string
		args  []any
	)
	bind := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", n+len(args)-1)
	}
	if reach.Owner != uuid.Nil {
		terms = append(terms, alias+"."+qi(core.ContentOwnerKey)+" = "+bind(reach.Owner))
	}
	if p := reach.Parent; p != nil {
		where := "own_p.id = " + alias + "." + qi(p.Column) + " AND own_p.tenant_id = " + bind(tenant.ID(ctx))
		if p.SoftDelete {
			where += " AND own_p.deleted_at IS NULL"
		}
		if !p.All {
			where += " AND own_p." + qi(core.ContentOwnerKey) + " = " + bind(p.Owner)
		}
		terms = append(terms, "EXISTS (SELECT 1 FROM "+s.qualify(domain.TableName(p.Schema))+" own_p WHERE "+where+")")
	}
	if len(terms) == 0 {
		return " AND 1 = 0", nil
	}
	return " AND (" + strings.Join(terms, " OR ") + ")", args
}

// listReachWhere is reachWhere for a list of table, which reads the whole type
// under the alias r and stops at a page. A caller who reaches rows two ways
// gets each way as a seek of its own. Joined by OR they give the database no
// index to start from, so a page read every row of the type: at 100,000 rows
// one took 1.5 seconds on MySQL. A parent every row of which is reached covers
// too much of the type to collect first, and the page fills early without it.
//
// It binds what reachWhere binds, in the same order, so a statement can hold
// both.
func (s *ContentStore) listReachWhere(ctx context.Context, reach core.RowReach, table string, n int) (string, []any) {
	where, args := s.reachWhere(ctx, reach, "r", n)
	p := reach.Parent
	if reach.All || reach.Owner == uuid.Nil || p == nil || p.All {
		return where, args
	}
	qi := dialect.Must(s.pool.Engine()).QuoteIdentifier
	owner := qi(core.ContentOwnerKey)
	live := ""
	if p.SoftDelete {
		live = " AND own_p.deleted_at IS NULL"
	}
	// The derived table keeps MySQL from running the union once for each row.
	return fmt.Sprintf(` AND r.id IN (SELECT reached.id FROM (
			SELECT own_r.id FROM %[1]s own_r WHERE own_r.tenant_id = $%[5]d AND own_r.%[2]s = $%[4]d
			UNION
			SELECT own_c.id FROM %[3]s own_p JOIN %[1]s own_c ON own_c.%[7]s = own_p.id
			WHERE own_p.tenant_id = $%[5]d AND own_p.%[2]s = $%[6]d%[8]s) reached)`,
		table, owner, s.qualify(domain.TableName(p.Schema)), n, n+1, n+2, qi(p.Column), live), args
}

// Reaches reports whether reach covers a row of which data is what a read or
// an event carries. It reads the owner from data, so it judges a row that was
// just deleted as well. Data that names no owner, such as an event from a
// writer that sends only what it changed, is out of every owner's reach.
func (s *ContentStore) Reaches(ctx context.Context, reach core.RowReach, data map[string]any) (bool, error) {
	if reach.All {
		return true, nil
	}
	if owner, ok := rowID(data[core.ContentOwnerKey]); ok && owner == reach.Owner {
		return true, nil
	}
	p := reach.Parent
	if p == nil {
		return false, nil
	}
	parent, ok := rowID(data[p.Column])
	if !ok {
		return false, nil
	}
	reached, err := s.reachable(ctx, p.Schema, []uuid.UUID{parent}, core.RowReach{All: p.All, Owner: p.Owner}, p.SoftDelete)
	return reached[parent], err
}

// rowID reads an id a row carries, which is never the nil UUID.
func rowID(v any) (uuid.UUID, bool) {
	switch id := v.(type) {
	case uuid.UUID:
		return id, id != uuid.Nil
	case string:
		parsed, err := uuid.Parse(id)
		return parsed, err == nil && parsed != uuid.Nil
	}
	return uuid.Nil, false
}

// reachable answers which of ids are rows of schemaName the caller's tenant
// holds and reach covers. live leaves out the deleted rows of a type that
// keeps them.
func (s *ContentStore) reachable(ctx context.Context, schemaName string, ids []uuid.UUID, reach core.RowReach, live bool) (map[uuid.UUID]bool, error) {
	engine := s.pool.Engine()
	out := make(map[uuid.UUID]bool, len(ids))
	ids = distinctIDs(ids)
	for start := 0; start < len(ids); start += maxBatchSize {
		chunk := ids[start:min(start+maxBatchSize, len(ids))]
		args := make([]any, 0, len(chunk)+4)
		args = append(args, tenant.ID(ctx))
		for _, id := range chunk {
			args = append(args, id)
		}
		where, bound := s.reachWhere(ctx, reach, "r", len(args)+1)
		if live {
			where += " AND r.deleted_at IS NULL"
		}
		if err := s.reachableChunk(ctx, engine, fmt.Sprintf(`SELECT r.id FROM %s r WHERE r.tenant_id = $1 AND r.id IN (%s)%s`,
			s.qualify(domain.TableName(schemaName)), numberedPlaceholders(2, len(chunk)), where), append(args, bound...), out); err != nil {
			return nil, fmt.Errorf("rows of %s in reach: %w", schemaName, err)
		}
	}
	return out, nil
}

func (s *ContentStore) reachableChunk(ctx context.Context, engine, query string, args []any, out map[uuid.UUID]bool) error {
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(scanUUID(engine, &id)); err != nil {
			return err
		}
		out[id] = true
	}
	return rows.Err()
}

// Writer is who a content write is made for.
type Writer struct {
	// Owner is the account a new row of a type with an owner belongs to.
	// uuid.Nil leaves the row with none.
	Owner uuid.UUID
	// Bound holds the write's relations to the rows the caller reaches.
	Bound bool
	// Related is the caller's reach for reading each type a relation of the
	// written type targets. A bound write to a type it does not name is
	// refused.
	Related map[string]core.RowReach
}

type writerKey struct{}

// WithWriter returns ctx for a store write made for w. A write on any other
// context stamps no owner and checks its relations against the tenant alone,
// which is a plugin's or a job's write, so an owner a caller put in the data
// is never the one stored.
func WithWriter(ctx context.Context, w Writer) context.Context {
	return context.WithValue(ctx, writerKey{}, w)
}

func writerOf(ctx context.Context) Writer {
	w, _ := ctx.Value(writerKey{}).(Writer)
	return w
}

// relatedReach is the rows of schemaName the write on ctx may link to.
func relatedReach(ctx context.Context, schemaName string) core.RowReach {
	w := writerOf(ctx)
	if !w.Bound {
		return everyRow
	}
	return w.Related[schemaName]
}

// checkRelationReach refuses the first value that names a row outside the
// writer's reach, with the error a row nobody holds gets.
func (s *ContentStore) checkRelationReach(ctx context.Context, values []core.RelationValue) error {
	if !writerOf(ctx).Bound {
		return nil
	}
	ids := map[string][]uuid.UUID{}
	for _, v := range values {
		if id, ok := rowID(v.Value); ok && !relatedReach(ctx, v.Target).All {
			ids[v.Target] = append(ids[v.Target], id)
		}
	}
	reached := make(map[string]map[uuid.UUID]bool, len(ids))
	for target, named := range ids {
		found, err := s.reachable(ctx, target, named, relatedReach(ctx, target), false)
		if err != nil {
			return err
		}
		reached[target] = found
	}
	for _, v := range values {
		if v.Value == nil || relatedReach(ctx, v.Target).All {
			continue
		}
		if id, ok := rowID(v.Value); !ok || !reached[v.Target][id] {
			return fmt.Errorf("%w: %w", domain.ErrValidation, &core.RelationTargetError{Field: v.Field})
		}
	}
	return nil
}

// ownerColumn is the owner a new row of sc is stamped with, and false when it
// takes none.
func ownerColumn(ctx context.Context, sc *domain.Schema) (uuid.UUID, bool) {
	owner := writerOf(ctx).Owner
	return owner, sc.WithOwner && owner != uuid.Nil
}
