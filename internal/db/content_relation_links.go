package db

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/db/dialect"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/i18n"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A many_to_many keeps its links in a pivot table, so the row's INSERT or
// UPDATE cannot carry them. A create or an update whose body names one writes
// the set in the entry's transaction, through the same statements the
// relations route runs, and the set replaces the stored one.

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

// bodyLinks returns the many_to_many sets data carries, as fields and ids.
// A has_one or a has_many keeps its key on the related entry, so neither an
// entry body nor the relations route writes it from this side, and a body
// that names one is refused rather than stored without it. So is a
// many_to_many whose value is not a list of ids.
func bodyLinks(sc *domain.Schema, data map[string]any) ([]domain.SchemaField, [][]uuid.UUID, error) {
	var (
		fields   []domain.SchemaField
		sets     [][]uuid.UUID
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
		if f.RelationType != domain.RelManyToMany {
			failures = append(failures, core.SchemaValidationError{
				Field: f.Name, Code: string(i18n.CodeValidationRelationNotWritable), Rule: "relation",
			})
			continue
		}
		ids, ok := linkIDs(v)
		if !ok {
			failures = append(failures, core.SchemaValidationError{
				Field: f.Name, Code: string(i18n.CodeValidationUUID), Rule: "relation",
			})
			continue
		}
		fields = append(fields, f)
		sets = append(sets, ids)
	}
	if len(failures) > 0 {
		return nil, nil, fmt.Errorf("%w: %w", domain.ErrValidation, &core.ContentValueError{Failures: failures})
	}
	return fields, sets, nil
}

// linkIDs reads a many_to_many value as ids. A null is the empty set.
func linkIDs(v any) ([]uuid.UUID, bool) {
	var raw []string
	switch list := v.(type) {
	case nil:
		return []uuid.UUID{}, true
	case []uuid.UUID:
		return list, true
	case []string:
		raw = list
	case []any:
		for _, item := range list {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			raw = append(raw, s)
		}
	default:
		return nil, false
	}
	ids := make([]uuid.UUID, 0, len(raw))
	for _, s := range raw {
		id, err := uuid.Parse(s)
		if err != nil {
			return nil, false
		}
		ids = append(ids, id)
	}
	return ids, true
}

// prepareLinks resolves the pivot of f on schemaName and gives the pivot and
// every target table its tenant column. It runs before the transaction
// opens: on MySQL a column added inside one would commit whatever the
// transaction had written so far.
func (s *ContentStore) prepareLinks(ctx context.Context, schemaName string, f domain.SchemaField, ids []uuid.UUID) (relationLinks, error) {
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

// prepareBodyLinks is prepareLinks for every set an entry body carries.
func (s *ContentStore) prepareBodyLinks(ctx context.Context, schemaName string, sc *domain.Schema, data map[string]any) ([]relationLinks, error) {
	fields, sets, err := bodyLinks(sc, data)
	if err != nil {
		return nil, err
	}
	links := make([]relationLinks, 0, len(fields))
	for i, f := range fields {
		l, err := s.prepareLinks(ctx, schemaName, f, sets[i])
		if err != nil {
			return nil, err
		}
		links = append(links, l)
	}
	return links, nil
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
	insert := dialect.InsertDoNothing(dialect.Must(s.pool.Engine()), l.pivot, []string{TenantColumnName, l.aCol, l.bCol}, []string{l.aCol, l.bCol})
	for _, target := range l.ids {
		if _, err := s.pool.Exec(ctx, insert, tenantID, id, target); err != nil {
			return fmt.Errorf("write links of %s: insert: %w", l.field.Name, err)
		}
	}
	return nil
}

// writeAllLinks is writeLinks for every set in links.
func (s *ContentStore) writeAllLinks(ctx context.Context, id uuid.UUID, links []relationLinks) error {
	for _, l := range links {
		if err := s.writeLinks(ctx, id, l); err != nil {
			return err
		}
	}
	return nil
}
