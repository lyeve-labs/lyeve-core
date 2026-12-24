package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/db/dialect"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
)

// ListSort names the column a list is ordered by and its direction. The zero
// value keeps the list's default order.
type ListSort struct {
	Column string
	Desc   bool
}

// String answers the sort as a query writes it: the column, with a leading
// minus when descending.
func (o ListSort) String() string {
	if o.Desc {
		return "-" + o.Column
	}
	return o.Column
}

// ListRange bounds a column, inclusively with GTE and LTE and strictly with
// GT and LT. A nil bound leaves that side open.
type ListRange struct {
	GTE any `json:"gte,omitempty"`
	LTE any `json:"lte,omitempty"`
	GT  any `json:"gt,omitempty"`
	LT  any `json:"lt,omitempty"`
}

// ListQuery is one page of an offset list: exact-match filters and ranges,
// both keyed by column, the conditions with any other operator, and the
// order. A condition may name a path to a related entry's field, which
// PathGate answers the caller's rights for, and with no PathGate a path is
// an unknown key.
type ListQuery struct {
	Limit      int
	Offset     int
	Filters    map[string]any
	Ranges     map[string]ListRange
	Conditions []ListCondition
	Sort       ListSort
	PathGate   PathGate
}

// orderBy answers the ORDER BY terms for o over the table aliased r. A row
// with no value comes last in both directions on every dialect: PostgreSQL
// puts NULL first in a descending order and MySQL and SQL Server in an
// ascending one, so a nullable column leads with a term of its own. The id
// breaks a tie in the same direction, so the order is total and a page
// boundary inside a run of equal values neither repeats nor skips a row.
//
// No index holds that term, so a list that orders by it alone reads and sorts
// every row its filters match. A list on a column with an index reads
// firstRows in place of its table, and the term then sorts only those rows.
func (o ListSort) orderBy(d dialect.Dialect) string {
	dir := " ASC"
	if o.Desc {
		dir = " DESC"
	}
	col := "r." + d.QuoteIdentifier(o.Column)
	terms := col + dir + ", r.id" + dir
	if !systemTimestamp(o.Column) {
		terms = "CASE WHEN " + col + " IS NULL THEN 1 ELSE 0 END, " + terms
	}
	return terms
}

// firstRows answers a derived table to read in place of table: of the rows
// that match where, the first n with a value in o's order and the first n
// with none in id order, n being a placeholder. valued and null narrow each
// half further, and an empty valued keeps no row with a value. Each half
// orders by what an index on the column serves, the value and then the id,
// or the id alone, so each reads about n rows. The first n rows in orderBy's
// order are all among them, because orderBy puts every row with a value
// ahead of every row without and keeps each half in that half's order.
//
// With keysOnly each half carries the id and the column alone, which is all
// orderBy reads, for a caller that projects its page's rows by id afterward.
// MySQL copies and sorts whatever a half selects, so a deep page that carried
// whole rows sorted every one of them on disk.
func (o ListSort) firstRows(d dialect.Dialect, table, where, valued, null, n string, keysOnly bool) string {
	dir := " ASC"
	if o.Desc {
		dir = " DESC"
	}
	col := "r." + d.QuoteIdentifier(o.Column)
	limit := "LIMIT " + n
	if d.Name() == "mssql" {
		limit = "OFFSET 0 ROWS FETCH NEXT " + n + " ROWS ONLY"
	}
	cols := "r.*"
	if keysOnly {
		cols = "r.id, " + col
	}
	half := func(cond, order string) string {
		return "SELECT * FROM (SELECT " + cols + " FROM " + table + " r WHERE " + where + " AND " + cond +
			" ORDER BY " + order + " " + limit + ") p"
	}
	halves := half(null, "r.id"+dir)
	if valued != "" {
		halves = half(valued, col+dir+", r.id"+dir) + " UNION ALL " + halves
	}
	return "(" + halves + ")"
}

// indexedField reports whether sc gives col an index that leads with it: the
// field's own index, its unique index, or an index over several fields that
// names it first. Without one each half of firstRows reads every row its
// filters match, so a list reads the table once rather than twice.
func indexedField(sc *domain.Schema, col string) bool {
	if f, ok := filterField(sc, col); ok && (f.Indexed || f.Unique) {
		return true
	}
	for _, idx := range sc.Indexes {
		if len(idx.Fields) > 0 && idx.Fields[0] == col {
			return true
		}
	}
	return false
}

// systemTimestamp reports whether col is one of the two timestamps every
// entry carries. Both are NOT NULL, so neither takes the NULL term. The
// tenant index on (tenant_id, created_at) serves an order on created_at
// only, and nothing indexes updated_at.
func systemTimestamp(col string) bool {
	return col == "created_at" || col == "updated_at"
}

// orderedField answers the field a list may sort or bound by col: the two
// system timestamps, and a number, integer, decimal, date or datetime field
// of sc. A text field is not one. Its order follows each dialect's collation,
// so one request would answer three orders, and an unindexed text column
// cannot be a key column on MySQL or SQL Server. An empty col answers no
// field and no error.
func orderedField(sc *domain.Schema, col string) (domain.SchemaField, error) {
	if col == "" {
		return domain.SchemaField{}, nil
	}
	if systemTimestamp(col) {
		return domain.SchemaField{Name: col, FieldType: "datetime", System: true}, nil
	}
	if f, ok := filterField(sc, col); ok {
		switch f.FieldType {
		case "number", "integer", "decimal", "date", "datetime":
			return f, nil
		}
	}
	return domain.SchemaField{}, fmt.Errorf("%w: cannot sort or bound by %q", domain.ErrBadRequest, col)
}

// typedRanges answers ranges with each bound parsed by the type of the field
// it names, in a new map. A column orderedField refuses, and a bound its field
// cannot hold, is domain.ErrBadRequest.
func typedRanges(sc *domain.Schema, ranges map[string]ListRange) (map[string]ListRange, error) {
	if len(ranges) == 0 {
		return nil, nil
	}
	out := make(map[string]ListRange, len(ranges))
	for col, r := range ranges {
		f, err := orderedField(sc, col)
		if err != nil {
			return nil, err
		}
		var typed ListRange
		if typed.GTE, err = rangeValue(f, r.GTE); err != nil {
			return nil, err
		}
		if typed.LTE, err = rangeValue(f, r.LTE); err != nil {
			return nil, err
		}
		if typed.GT, err = rangeValue(f, r.GT); err != nil {
			return nil, err
		}
		if typed.LT, err = rangeValue(f, r.LT); err != nil {
			return nil, err
		}
		out[col] = typed
	}
	return out, nil
}

// rangeValue parses one bound by its field's type: a number, an integer and
// a decimal as an equality filter parses them, a date written 2006-01-02, and
// a datetime in any form a write accepts, read as UTC.
func rangeValue(f domain.SchemaField, v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch f.FieldType {
	case "date":
		str, ok := v.(string)
		if _, err := time.Parse(time.DateOnly, str); !ok || err != nil {
			return nil, fmt.Errorf("%w: filter %q: not a date", domain.ErrBadRequest, f.Name)
		}
		return str, nil
	case "datetime":
		str, _ := v.(string)
		at, ok := ParseContentTime(str)
		if !ok {
			return nil, fmt.Errorf("%w: filter %q: not a datetime", domain.ErrBadRequest, f.Name)
		}
		return at, nil
	}
	return filterValue(f, v)
}

// listCursorSorted is ListCursorSorted for a sort that names a column.
func (s *ContentStore) listCursorSorted(ctx context.Context, sc *domain.Schema, table, cursor string, limit int, drafts bool, sort ListSort) ([]*domain.Content, error) {
	if _, err := orderedField(sc, sort.Column); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 1000 {
		limit = 20
	}
	engine := s.pool.Engine()
	d := dialect.Must(engine)
	limitClause := "LIMIT $1"
	if engine == "mssql" {
		limitClause = "OFFSET 0 ROWS FETCH NEXT $1 ROWS ONLY"
	}
	args := []any{limit, tenant.ID(ctx)}
	where := "r.tenant_id = $2" + softDeleteWhere(sc) + draftWhere(sc, "r", drafts)
	col := "r." + d.QuoteIdentifier(sort.Column)
	valued, null := col+" IS NOT NULL", col+" IS NULL"
	if cursor != "" {
		cursorID, err := uuid.Parse(cursor)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid cursor", domain.ErrBadRequest)
		}
		args = append(args, cursorID)
		if valued, null, err = s.afterCursor(ctx, d, sc, table, sort, cursorID, drafts); err != nil {
			return nil, err
		}
	}
	from := table
	switch {
	case !systemTimestamp(sort.Column):
		from, where = sort.firstRows(d, table, where, valued, null, "$1", false), ""
	case cursor != "":
		where = "WHERE " + where + " AND " + valued
	default:
		where = "WHERE " + where
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT id, created_at, updated_at,
		       %s
		FROM %s r
		%s
		ORDER BY %s
		%s`, dataColumnExpr(engine, sc, "r"), from, where, sort.orderBy(d), limitClause), args...)
	if err != nil {
		return nil, fmt.Errorf("list cursor %s: %w", table, err)
	}
	defer rows.Close()

	items := make([]*domain.Content, 0)
	for rows.Next() {
		c, scanErr := scanFullRow(engine, rows, sc.Name, sc)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, c)
	}
	return items, rows.Err()
}

// afterCursor answers the predicates that keep the rows after the cursor row
// in sort's order, with $2 the tenant and $3 the cursor's id: valued over the
// rows with a value and null over the rows without, empty when it keeps none.
// A system timestamp holds no NULL, so null is empty and valued keeps every
// row after the cursor. The cursor row's value is read by a subquery, so it
// is compared as stored: a number read back through JSON is a float64 and
// would lose digits. Whether that value is NULL picks the predicates, because
// the rows after a NULL are the NULLs with a later id, and the rows after a
// value include every NULL. The value bounds the column on its own as well,
// so an index on the column can start the read at the cursor.
//
// Both reads of the cursor row see only a row the list would serve this
// caller. A deleted row, or a draft for a caller who cannot read drafts,
// answers as an id that names nothing, or the next page would say where the
// hidden row's value falls.
func (s *ContentStore) afterCursor(ctx context.Context, d dialect.Dialect, sc *domain.Schema, table string, sort ListSort, cursorID uuid.UUID, drafts bool) (valued, null string, err error) {
	qcol := d.QuoteIdentifier(sort.Column)
	visible := softDeleteWhere(sc) + draftWhere(sc, "c", drafts)
	row, err := s.pool.QueryRow(ctx, fmt.Sprintf(
		`SELECT CASE WHEN c.%s IS NULL THEN 1 ELSE 0 END FROM %s c WHERE c.id = $1 AND c.tenant_id = $2%s`, qcol, table, visible),
		cursorID, tenant.ID(ctx))
	if err != nil {
		return "", "", fmt.Errorf("list cursor %s: %w", table, err)
	}
	var isNull int
	if err := row.Scan(&isNull); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", fmt.Errorf("%w: the cursor names no entry", domain.ErrBadRequest)
		}
		return "", "", fmt.Errorf("list cursor %s: %w", table, err)
	}
	cmp := ">"
	if sort.Desc {
		cmp = "<"
	}
	col := "r." + qcol
	if isNull == 1 {
		return "", fmt.Sprintf("%s IS NULL AND r.id %s $3", col, cmp), nil
	}
	value := fmt.Sprintf("(SELECT c.%s FROM %s c WHERE c.id = $3 AND c.tenant_id = $2%s)", qcol, table, visible)
	valued = fmt.Sprintf("%s %s= %s AND (%s %s %s OR r.id %s $3)", col, cmp, value, col, cmp, value, cmp)
	if systemTimestamp(sort.Column) {
		return valued, "", nil
	}
	return valued, col + " IS NULL", nil
}
