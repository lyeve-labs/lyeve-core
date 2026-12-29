package db

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/db/dialect"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/i18n"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A has_one, has_many or many_to_many keeps nothing on the row, so the row's
// INSERT or UPDATE cannot carry it. Every write that takes entry data reads
// those fields from the data itself, in the write's transaction:
//
//   - a many_to_many set is written through the statements the relations
//     route runs, and replaces the stored set.
//   - a has_one or has_many keeps its key on the related entry, so nothing
//     here can write it. A value equal to what a read returns changes
//     nothing and is accepted, so an entry read with populate saves back as
//     it was. Any other value is refused naming the field, never dropped.
//
// Each value is an id, an entry as populate returns it, read by its id, or
// a list of either, as the kind takes.

// MaxLinksPerField is the most ids one many_to_many value may carry. A set
// over it is refused, so one write holds its target rows locked for a
// bounded number of statements.
const MaxLinksPerField = 1000

// linkInsertRows is the most links one pivot insert carries. A statement binds
// the tenant and the entry once and each target once, so it stays far under
// the SQL Server limit of 2,100 parameters.
const linkInsertRows = 500

// relationLinks is one many_to_many set ready to write: its pivot resolved
// and every table it touches given its tenant column, which has to happen
// before a transaction opens.
type relationLinks struct {
	field   domain.SchemaField
	pivot   string
	aCol    string
	bCol    string
	ids     []uuid.UUID
	targets []core.RelationValue
}

// inverseValue is a has_one or has_many value to compare with the entries
// pointing back. key is the column of table that points back, or empty when
// the definition gives none, so nothing can point back.
type inverseValue struct {
	field  domain.SchemaField
	table  string
	key    string
	target *domain.Schema
	ids    []uuid.UUID
}

// bodyRelations is what an entry's data carries for the fields that keep
// nothing on the row.
type bodyRelations struct {
	links   []relationLinks
	inverse []inverseValue
}

func (b bodyRelations) empty() bool { return len(b.links) == 0 && len(b.inverse) == 0 }

// apply runs b for the entry id in the transaction ctx carries, after the
// row is written: each inverse value is compared, then each set written.
func (b bodyRelations) apply(ctx context.Context, s *ContentStore, id uuid.UUID) error {
	for _, v := range b.inverse {
		if err := s.checkInverse(ctx, id, v); err != nil {
			return err
		}
	}
	for _, l := range b.links {
		if err := s.writeLinks(ctx, id, l); err != nil {
			return err
		}
	}
	return nil
}

// relationRefused is the validation refusal of the fields in failures.
func relationRefused(failures []core.SchemaValidationError) error {
	return fmt.Errorf("%w: %w", domain.ErrValidation, &core.ContentValueError{Failures: failures})
}

func refusal(f domain.SchemaField, code i18n.Code) core.SchemaValidationError {
	return core.SchemaValidationError{Field: f.Name, Code: string(code), Rule: "relation"}
}

// relationIDs reads a relation value as ids. A list field takes a list of
// ids and entries, and a has_one an id or an entry. A null is no ids.
func relationIDs(v any, list bool) ([]uuid.UUID, bool) {
	if v == nil {
		return []uuid.UUID{}, true
	}
	items, isList := listItems(v)
	if isList != list {
		return nil, false
	}
	if !list {
		items = []any{v}
	}
	ids := make([]uuid.UUID, 0, len(items))
	for _, item := range items {
		if entry, ok := item.(map[string]any); ok {
			item = entry["id"]
		}
		switch id := item.(type) {
		case uuid.UUID:
			ids = append(ids, id)
		case string:
			parsed, err := uuid.Parse(id)
			if err != nil {
				return nil, false
			}
			ids = append(ids, parsed)
		default:
			return nil, false
		}
	}
	return ids, true
}

// listItems answers the items of a list value, and false for any other.
func listItems(v any) ([]any, bool) {
	var items []any
	switch list := v.(type) {
	case []any:
		return list, true
	case []string:
		for _, s := range list {
			items = append(items, s)
		}
	case []uuid.UUID:
		for _, id := range list {
			items = append(items, id)
		}
	case []map[string]any:
		for _, entry := range list {
			items = append(items, entry)
		}
	default:
		return nil, false
	}
	return items, true
}

// prepareBodyRelations reads the fields data carries that keep nothing on
// the row of schemaName and readies each one before the write's
// transaction opens. A value of the wrong shape is refused naming its field.
func (s *ContentStore) prepareBodyRelations(ctx context.Context, schemaName string, sc *domain.Schema, data map[string]any) (bodyRelations, error) {
	type sent struct {
		field domain.SchemaField
		ids   []uuid.UUID
	}
	var (
		values   []sent
		failures []core.SchemaValidationError
	)
	for _, f := range sc.Fields {
		if f.System || !isVirtualRelationField(f) {
			continue
		}
		v, ok := data[f.Name]
		if !ok {
			continue
		}
		ids, ok := relationIDs(v, f.RelationType != domain.RelHasOne)
		if !ok {
			failures = append(failures, refusal(f, i18n.CodeValidationUUID))
			continue
		}
		values = append(values, sent{field: f, ids: ids})
	}
	if len(failures) > 0 {
		return bodyRelations{}, relationRefused(failures)
	}
	var b bodyRelations
	for _, v := range values {
		if v.field.RelationType == domain.RelManyToMany {
			l, err := s.prepareLinks(ctx, schemaName, v.field, v.ids)
			if err != nil {
				return bodyRelations{}, err
			}
			b.links = append(b.links, l)
			continue
		}
		iv, err := s.prepareInverse(ctx, schemaName, v.field, v.ids)
		if err != nil {
			return bodyRelations{}, err
		}
		b.inverse = append(b.inverse, iv)
	}
	return b, nil
}

// prepareLinks resolves the pivot of f on schemaName and gives the pivot and
// every target table its tenant column. It runs before the transaction
// opens: on MySQL a column added inside one would commit whatever the
// transaction had written so far.
//
// A type related to itself names one key column twice, so the schema engine
// creates no pivot for it and the field keeps no links. Its value is refused
// naming the field before any table is read.
func (s *ContentStore) prepareLinks(ctx context.Context, schemaName string, f domain.SchemaField, ids []uuid.UUID) (relationLinks, error) {
	if len(ids) > MaxLinksPerField {
		return relationLinks{}, relationRefused([]core.SchemaValidationError{refusal(f, i18n.CodeValidationMaxLength)})
	}
	if pivotColumn(schemaName) == pivotColumn(f.RelationTo) {
		return relationLinks{}, relationRefused([]core.SchemaValidationError{refusal(f, i18n.CodeValidationRelationSelfLink)})
	}
	pivot, err := s.pivotTable(ctx, schemaName, f)
	if err != nil {
		return relationLinks{}, fmt.Errorf("links of %s.%s: %w", schemaName, f.Name, err)
	}
	if err := s.ensureTable(ctx, pivot); err != nil {
		return relationLinks{}, fmt.Errorf("links of %s.%s: ensure pivot tenant column: %w", schemaName, f.Name, err)
	}
	targets := make([]core.RelationValue, 0, len(ids))
	for _, id := range ids {
		targets = append(targets, core.RelationValue{Field: f.Name, Target: f.RelationTo, Value: id})
	}
	if err := s.ensureTargetTables(ctx, targets); err != nil {
		return relationLinks{}, err
	}
	return relationLinks{
		field:   f,
		pivot:   s.qualify(pivot),
		aCol:    pivotColumn(schemaName),
		bCol:    pivotColumn(f.RelationTo),
		ids:     ids,
		targets: targets,
	}, nil
}

// prepareInverse resolves the column of f's target that points back at
// schemaName, by the rule populate reads it with, and the target's table.
func (s *ContentStore) prepareInverse(ctx context.Context, schemaName string, f domain.SchemaField, ids []uuid.UUID) (inverseValue, error) {
	v := inverseValue{field: f, ids: ids}
	target, table, err := s.table(ctx, f.RelationTo)
	if err != nil {
		return inverseValue{}, fmt.Errorf("inverse of %s.%s: %w", schemaName, f.Name, err)
	}
	if key, ok := core.InverseKey(schemaName, f, target); ok {
		v.key, v.table, v.target = key, table, target
	}
	return v, nil
}

// checkInverse compares v with the entries of the caller's tenant pointing
// back at the entry id, in the transaction ctx carries. It accepts the value
// a read returns, for a reader who sees drafts and for one who sees only
// published entries: the set of their ids for a has_many, and the newest
// entry for a has_one, or nothing when none points back. Anything else would
// change which entries point back, which only their belongs_to can, so it is
// refused naming the field.
//
// Each read stops one row past what the value could match: the newest row
// for a has_one, and one more than the ids sent for a has_many, since a
// stored set with more rows cannot equal the sent one.
func (s *ContentStore) checkInverse(ctx context.Context, id uuid.UUID, v inverseValue) error {
	notWritable := relationRefused([]core.SchemaValidationError{refusal(v.field, i18n.CodeValidationRelationNotWritable)})
	if v.key == "" {
		if len(v.ids) == 0 {
			return nil
		}
		return notWritable
	}
	one := v.field.RelationType == domain.RelHasOne
	limit := 1
	if !one {
		limit = len(uniqueIDs(v.ids)) + 1
	}
	every, err := s.inverseIDs(ctx, id, v, false, limit)
	if err != nil {
		return err
	}
	if readsAs(v.ids, every, one) {
		return nil
	}
	if !v.target.WithDraftPublish {
		return notWritable
	}
	visible, err := s.inverseIDs(ctx, id, v, true, limit)
	if err != nil {
		return err
	}
	if readsAs(v.ids, visible, one) {
		return nil
	}
	return notWritable
}

// inverseIDs reads up to limit ids of the entries pointing back at id, newest
// first, only the published ones when published is set, and only the ones the
// writer on ctx reaches, as a read serves them.
func (s *ContentStore) inverseIDs(ctx context.Context, id uuid.UUID, v inverseValue, published bool, limit int) ([]uuid.UUID, error) {
	where := ""
	if published {
		where = " AND (r._status = 'published' OR r._status IS NULL)"
	}
	if v.target.WithSoftDelete {
		where += " AND r.deleted_at IS NULL"
	}
	reached, bound := s.reachWhere(ctx, relatedReach(ctx, v.field.RelationTo), "r", 3)
	where += reached
	engine := s.pool.Engine()
	d := dialect.Must(engine)
	rows, err := s.pool.Query(ctx, fmt.Sprintf(
		`SELECT r.id FROM %s r WHERE r.%s = $1 AND r.tenant_id = $2%s ORDER BY r.created_at DESC, r.id DESC %s%s`,
		v.table, d.QuoteIdentifier(v.key), where, dialect.LimitOffset(d, limit, 0), relatedPlan(engine)), append([]any{id, tenant.ID(ctx)}, bound...)...)
	if err != nil {
		return nil, fmt.Errorf("read %s of %s: %w", v.field.Name, id, err)
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var rid uuid.UUID
		if err := rows.Scan(scanUUID(engine, &rid)); err != nil {
			return nil, fmt.Errorf("read %s of %s: %w", v.field.Name, id, err)
		}
		ids = append(ids, rid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read %s of %s: %w", v.field.Name, id, err)
	}
	return ids, nil
}

// readsAs reports whether sent is what a read of stored returns: its newest
// entry for a has_one, every entry for a has_many.
func readsAs(sent, stored []uuid.UUID, one bool) bool {
	if one {
		if len(stored) == 0 {
			return len(sent) == 0
		}
		return len(sent) == 1 && sent[0] == stored[0]
	}
	want := make(map[uuid.UUID]bool, len(stored))
	for _, id := range stored {
		want[id] = true
	}
	got := make(map[uuid.UUID]bool, len(sent))
	for _, id := range sent {
		if !want[id] {
			return false
		}
		got[id] = true
	}
	return len(got) == len(want)
}

// writeLinks replaces the links of the entry id with l, in the transaction
// ctx carries. Every target must be a row of the caller's tenant: one that
// is not refuses the whole set as a validation error naming the field, the
// same for a row another tenant holds and a row nobody holds.
func (s *ContentStore) writeLinks(ctx context.Context, id uuid.UUID, l relationLinks) error {
	if err := s.checkRelationTargets(ctx, l.targets); err != nil {
		return err
	}
	tenantID := tenant.ID(ctx)
	if _, err := s.pool.Exec(ctx,
		fmt.Sprintf(`DELETE FROM %s WHERE %s = $1 AND tenant_id = $2`, l.pivot, l.aCol), id, tenantID); err != nil {
		return fmt.Errorf("write links of %s: delete: %w", l.field.Name, err)
	}
	targets := uniqueIDs(l.ids)
	for start := 0; start < len(targets); start += linkInsertRows {
		chunk := targets[start:min(start+linkInsertRows, len(targets))]
		args := make([]any, 0, len(chunk)+2)
		args = append(args, tenantID, id)
		for _, target := range chunk {
			args = append(args, target)
		}
		if _, err := s.pool.Exec(ctx, insertLinksSQL(s.pool.Engine(), l, len(chunk)), args...); err != nil {
			return fmt.Errorf("write links of %s: insert: %w", l.field.Name, err)
		}
	}
	return nil
}

// insertLinksSQL is one statement that inserts n links of l, binding the
// tenant as $1, the entry as $2 and each target after them. A link already
// stored, which only a concurrent write of the same entry leaves, is kept.
func insertLinksSQL(engine string, l relationLinks, n int) string {
	cols := TenantColumnName + ", " + l.aCol + ", " + l.bCol
	rows := make([]string, n)
	for i := range rows {
		rows[i] = fmt.Sprintf("($1, $2, $%d)", i+3)
	}
	values := strings.Join(rows, ", ")
	switch engine {
	case "mysql":
		return fmt.Sprintf("INSERT INTO %s (%s) VALUES %s ON DUPLICATE KEY UPDATE %s = %s", l.pivot, cols, values, l.aCol, l.aCol)
	case "mssql":
		// HOLDLOCK keeps two writers of one entry from both taking the NOT
		// MATCHED path for the same link.
		return fmt.Sprintf("MERGE %s WITH (HOLDLOCK) AS t USING (VALUES %s) AS s(%s) ON t.%s = s.%s AND t.%s = s.%s "+
			"WHEN NOT MATCHED THEN INSERT (%s) VALUES (s.%s, s.%s, s.%s);",
			l.pivot, values, cols, l.aCol, l.aCol, l.bCol, l.bCol, cols, TenantColumnName, l.aCol, l.bCol)
	default:
		return fmt.Sprintf("INSERT INTO %s (%s) VALUES %s ON CONFLICT (%s, %s) DO NOTHING", l.pivot, cols, values, l.aCol, l.bCol)
	}
}

// uniqueIDs returns ids without repeats, in their first order.
func uniqueIDs(ids []uuid.UUID) []uuid.UUID {
	seen := make(map[uuid.UUID]bool, len(ids))
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
