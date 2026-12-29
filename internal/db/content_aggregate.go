package db

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// ErrNotGroupable refuses a group field core.GroupableField does not take, or
// one the type does not have.
var ErrNotGroupable = fmt.Errorf("%w: content does not group by this field", domain.ErrValidation)

// ContentCount is how many rows match a query, and how many hold each value
// of a group field.
type ContentCount struct {
	Count  int64          `json:"count"`
	Groups []ContentGroup `json:"groups"`
	// More is true when the rows hold more values than Groups lists.
	More bool `json:"more"`
}

// ContentGroup is the rows that hold one value. A nil Value is the rows with
// none.
type ContentGroup struct {
	Value any   `json:"value"`
	Count int64 `json:"count"`
}

// Aggregate counts the rows ListPage serves for q over all its pages, and
// with a groupBy the rows for each value of that field: at most
// core.MaxContentGroups values, the largest count first and then in value
// order, with no value last. groupBy names the field or its column. The
// limit, the offset and the sort of q are not read.
//
// It reads the database every time. A cached count would have to be keyed by
// the caller's reach.
func (s *ContentStore) Aggregate(ctx context.Context, schemaName string, q ListQuery, groupBy string) (*ContentCount, error) {
	sc, table, err := s.table(ctx, schemaName)
	if err != nil {
		return nil, err
	}
	var f domain.SchemaField
	if groupBy != "" {
		var ok bool
		if f, ok = groupField(sc, groupBy); !ok {
			return nil, ErrNotGroupable
		}
	}
	// One group past the cap says whether there are more.
	q.Limit, q.Offset, q.Sort = core.MaxContentGroups+1, 0, ListSort{}
	q, paths, err := s.typedQuery(ctx, schemaName, sc, q)
	if err != nil {
		return nil, err
	}
	plan := s.listPlanFor(tenant.ID(ctx), schemaName, sc)
	where, args, err := s.listWhere(ctx, plan, table, q, paths)
	if err != nil {
		return nil, err
	}
	// On SQL Server a kept plan of few rows looks up each row it counts, which
	// took a group over 400,000 rows from 60 ms to 1.6 s. It may use every
	// core, because groups counted on one core took 4 times as long.
	fresh := ownPlan(s.pool.Engine(), "")
	out := &ContentCount{Groups: []ContentGroup{}}
	if groupBy == "" {
		// listWhere always binds a limit and an offset, so the one row is paged.
		row, err := s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+table+" r "+where+" ORDER BY 1 "+plan.pagination+fresh, args...)
		if err != nil {
			return nil, fmt.Errorf("content count %s: %w", table, err)
		}
		if err := row.Scan(&out.Count); err != nil {
			return nil, fmt.Errorf("content count %s: %w", table, err)
		}
		return out, nil
	}

	selected, keys := groupKey(s.pool.Engine(), f, "r."+plan.dialect.QuoteIdentifier(fieldColumn(f)))
	// The window sums every group before the limit cuts them, so the whole
	// count and the groups come from one read of the rows.
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT k.v, COUNT(*), SUM(COUNT(*)) OVER ()
		FROM (SELECT %s FROM %s r %s) k
		GROUP BY %s
		ORDER BY COUNT(*) DESC, CASE WHEN k.v IS NULL THEN 1 ELSE 0 END, %s
		%s%s`, selected, table, where, keys, keys, plan.pagination, fresh), args...)
	if err != nil {
		return nil, fmt.Errorf("content groups %s: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		g, err := scanGroup(rows, f, &out.Count)
		if err != nil {
			return nil, fmt.Errorf("content groups %s: %w", table, err)
		}
		if len(out.Groups) == core.MaxContentGroups {
			out.More = true
			continue
		}
		out.Groups = append(out.Groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("content groups %s: %w", table, err)
	}
	return out, nil
}

// groupField answers the field of sc that name groups by: the field whose
// column it is, as a filter names one, or the field itself.
func groupField(sc *domain.Schema, name string) (domain.SchemaField, bool) {
	f, ok := filterField(sc, name)
	if !ok {
		i := slices.IndexFunc(sc.Fields, func(f domain.SchemaField) bool { return !f.System && f.Name == name })
		if i < 0 {
			return f, false
		}
		f = sc.Fields[i]
	}
	return f, core.GroupableField(f)
}

// groupKey answers what a grouped count selects for col, the column of f,
// with the value as v, and the columns of that selection it groups and
// orders by.
//
// Text groups by its exact characters. MySQL compares it without regard to
// case and accents, and SQL Server's default collation without regard to case,
// so Open and open would be one group there and two on PostgreSQL. SQL Server
// also pads the shorter of two values with spaces under every collation, so
// there the length is a key too. A text column that holds the empty string has
// no value, as the empty filter reads it. SQL Server orders a UNIQUEIDENTIFIER
// by its last bytes first, so a key is read as text.
func groupKey(engine string, f domain.SchemaField, col string) (selected, keys string) {
	switch {
	case TextField(f.FieldType):
		exact := map[string]string{
			"postgres": col + ` COLLATE "C"`,
			"mysql":    "CAST(" + col + " AS BINARY)",
			"mssql":    col + " COLLATE Latin1_General_100_BIN2",
		}[engine]
		selected = "CASE WHEN " + blankExpr(engine, f, col) + " THEN NULL ELSE " + exact + " END AS v"
		if engine == "mssql" {
			return selected + ", NULLIF(DATALENGTH(" + col + "), 0) AS n", "k.v, k.n"
		}
		return selected, "k.v"
	case f.FieldType == "relation" && engine == "mssql":
		return "CAST(" + col + " AS CHAR(36)) AS v", "k.v"
	}
	return col + " AS v", "k.v"
}

// scanGroup reads one group of f and the count of every row into total. The
// value is what an entry's data holds for f.
func scanGroup(rows *sql.Rows, f domain.SchemaField, total *int64) (ContentGroup, error) {
	var g ContentGroup
	if f.FieldType == "boolean" {
		var v sql.NullBool
		err := rows.Scan(&v, &g.Count, total)
		if v.Valid {
			g.Value = v.Bool
		}
		return g, err
	}
	var v sql.NullString
	err := rows.Scan(&v, &g.Count, total)
	if v.Valid {
		g.Value = v.String
		if f.FieldType == "relation" {
			g.Value = strings.ToLower(v.String)
		}
	}
	return g, err
}
