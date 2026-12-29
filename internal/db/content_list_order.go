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
	"github.com/lyeve-labs/lyeve-core/pkg/core"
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
// an unknown key. Rows is the rows the caller reaches, and its zero value
// lists none, so a caller that resolved no reach serves an empty page.
type ListQuery struct {
	Limit      int
	Offset     int
	Filters    map[string]any
	Ranges     map[string]ListRange
	Conditions []ListCondition
	Sort       ListSort
	PathGate   PathGate
	Rows       core.RowReach
}

// narrowed reports whether q, with its conditions on related entries apart in
// paths, holds the list to fewer rows than the caller's tenant serves.
func (q ListQuery) narrowed(paths []pathCondition) bool {
	return len(q.Filters)+len(q.Ranges)+len(q.Conditions)+len(paths) > 0 || !q.Rows.All
}

// orderBy answers the ORDER BY terms for o over the table aliased r. A row
// with no value comes last in both directions on every dialect: PostgreSQL
// puts NULL first in a descending order and MySQL and SQL Server in an
// ascending one, so a nullable column leads with a term of its own. The id
// breaks a tie in the same direction, so the order is total and a page
// boundary inside a run of equal values neither repeats nor skips a row.
//
// No index holds that term, so a list that orders by it alone reads and sorts
// every row its filters match. A list on a column with an index reads the
// rows with a value apart from the rows without one, through page or
// firstRows, and the term then sorts only the rows those read.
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

// freshPlan answers the hint a statement that reads a list sorted by o ends
// with. SQL Server keeps one plan for a statement text, compiled for the
// values it first ran with. For a tenant or a filter value with many rows that
// plan walks the sort column's index until the page fills, and one with few
// rows then walked the whole index: at 400,000 rows a page took 1.1 s where
// its own plan takes 1 ms. So each run compiles its own plan, which costs
// about 4 ms.
//
// The tenant index serves the default order and created_at for every tenant
// alike, so a list in either order takes the hint only when it is narrowed
// past its tenant. more is any further hint, each led by a comma. It is for a
// sort an index serves, and a sort with none does without it.
func (o ListSort) freshPlan(d dialect.Dialect, sc *domain.Schema, narrowed bool, more string) string {
	switch {
	case o.Column == "" || o.Column == "created_at":
		if !narrowed {
			return ""
		}
	case !indexedField(sc, o.Column):
		more = ""
	}
	return ownPlan(d.Name(), more)
}

// ownPlan answers the hint that has SQL Server compile a statement for the
// values of this run and keep no plan of it, with more after it. It is empty
// on the other engines.
func ownPlan(engine, more string) string {
	if engine != "mssql" {
		return ""
	}
	return " OPTION (RECOMPILE" + more + ")"
}

// onOneCore keeps a page's plan off the other cores. SQL Server prices each
// row an index walk looks up as a read from disk, so a page of 1,500 rows
// already ran on every core and 16 clients got 5 pages a second, not 545. A
// sort with no index does read every row, and one core made it 6 times slower.
const onOneCore = ", MAXDOP 1"

// relatedPlan answers the hint a read of the entries related to one entry or
// to a batch of them ends with. The plan SQL Server kept for an entry with
// many links walks the related table in the list's order, and the one it kept
// for an entry with few looks each link up by key. At 400,000 rows a page
// took 1.7 s on either's plan for the other, and 5 to 8 ms on its own. A batch
// for an entry with 200,000 links took 2 to 7 s on every core and 0.1 s on
// one.
func relatedPlan(engine string) string {
	return ownPlan(engine, onOneCore)
}

// planOffset is the largest offset a page's plan is compiled for on SQL
// Server. Compiled for its true offset, a page at 10,000 sorted the whole
// table in 1.2 s, where the walk takes 50 ms. Compiled for offset 0, a value
// with few rows was still walked at a deep offset.
const planOffset = 200

// pagePlan is freshPlan for a page at offset, which the statement binds as $3.
func (o ListSort) pagePlan(d dialect.Dialect, sc *domain.Schema, narrowed bool, offset int) string {
	return o.freshPlan(d, sc, narrowed, fmt.Sprintf("%s, OPTIMIZE FOR ($3 = %d)", onOneCore, min(offset, planOffset)))
}

// firstRows answers a derived table to read in place of table: of the rows
// that match where, the first n with a value in o's order and the first n
// with none in id order, n being a placeholder. valued and null narrow each
// half further, and an empty valued keeps no row with a value. Each half
// orders by what an index on the column serves, the value and then the id,
// or the id alone, so each reads about n rows. The first n rows in orderBy's
// order are all among them, because orderBy puts every row with a value
// ahead of every row without and keeps each half in that half's order.
func (o ListSort) firstRows(d dialect.Dialect, table, where, valued, null, n string) string {
	dir := " ASC"
	if o.Desc {
		dir = " DESC"
	}
	col := "r." + d.QuoteIdentifier(o.Column)
	limit := "LIMIT " + n
	if d.Name() == "mssql" {
		limit = "OFFSET 0 ROWS FETCH NEXT " + n + " ROWS ONLY"
	}
	half := func(cond, order string) string {
		return "SELECT * FROM (SELECT r.* FROM " + table + " r WHERE " + where + " AND " + cond +
			" ORDER BY " + order + " " + limit + ") p"
	}
	halves := half(null, "r.id"+dir)
	if valued != "" {
		halves = half(valued, col+dir+", r.id"+dir) + " UNION ALL " + halves
	}
	return "(" + halves + ")"
}

// page answers one offset page of a list sorted by a column with an index.
// where is the list's WHERE clause. read answers one window, by limit and
// offset, of the rows that match a WHERE clause in an order, and count
// answers how many rows match one. The list holds the rows with a value in
// o's order and then the rows without one in id order. So the page reads the
// window of the rows with a value, which the index serves, and reads the
// rows without one only when the values run out before the page fills. Each
// window sorts at most its own half. Merged from a union of both halves,
// MySQL copied the halves into temporary tables and sorted every row of them
// a second time.
//
// A page that starts past the last value first asks whether any row has no
// value, and only then counts the values to find where among the rows
// without one it starts.
func (o ListSort) page(d dialect.Dialect, where string, read func(where, order string, limit, offset int) ([]*domain.Content, error),
	count func(where string) (int, error), limit, offset int) ([]*domain.Content, error) {
	dir := " ASC"
	if o.Desc {
		dir = " DESC"
	}
	col := "r." + d.QuoteIdentifier(o.Column)
	valued, null := where+" AND "+col+" IS NOT NULL", where+" AND "+col+" IS NULL"
	items, err := read(valued, col+dir+", r.id"+dir, limit, offset)
	if err != nil || len(items) == limit {
		return items, err
	}
	nullOffset := 0
	if len(items) == 0 && offset > 0 {
		first, err := read(null, "r.id"+dir, 1, 0)
		if err != nil || len(first) == 0 {
			return items, err
		}
		values, err := count(valued)
		if err != nil {
			return nil, err
		}
		// A write between the statements can leave more values than the
		// offset, and the page then starts at the first row without one.
		nullOffset = max(offset-values, 0)
	}
	nulls, err := read(null, "r.id"+dir, limit-len(items), nullOffset)
	if err != nil {
		return nil, err
	}
	// Each read is a statement of its own, so a write between them can empty
	// the column of a row the first read served, and the second then reads
	// it again. A page answers each id once.
	seen := make(map[uuid.UUID]bool, len(items))
	for _, c := range items {
		seen[c.ID] = true
	}
	for _, c := range nulls {
		if !seen[c.ID] {
			items = append(items, c)
		}
	}
	return items, nil
}

// indexedField reports whether sc gives col an index that leads with it: the
// field's own index, its unique index, or an index over several fields that
// names it first. Without one each half reads every row its filters match,
// so a list reads the table once rather than twice.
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
func (s *ContentStore) listCursorSorted(ctx context.Context, sc *domain.Schema, table, cursor string, limit int, drafts bool, sort ListSort, reach core.RowReach) ([]*domain.Content, error) {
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
	first := 3
	if cursor != "" {
		first = 4
	}
	reached, bound := s.listReachWhere(ctx, reach, table, first)
	where := "r.tenant_id = $2" + softDeleteWhere(sc) + draftWhere(sc, "r", drafts) + reached
	col := "r." + d.QuoteIdentifier(sort.Column)
	valued, null := col+" IS NOT NULL", col+" IS NULL"
	if cursor != "" {
		cursorID, err := uuid.Parse(cursor)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid cursor", domain.ErrBadRequest)
		}
		args = append(args, cursorID)
		if valued, null, err = s.afterCursor(ctx, d, sc, table, sort, cursorID, drafts, reach); err != nil {
			return nil, err
		}
	}
	args = append(args, bound...)
	from := table
	switch {
	case !systemTimestamp(sort.Column):
		from, where = sort.firstRows(d, table, where, valued, null, "$1"), ""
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
		%s%s`, dataColumnExpr(engine, sc, "r"), from, where, sort.orderBy(d), limitClause, sort.freshPlan(d, sc, !reach.All, onOneCore)), args...)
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
// caller. A deleted row, a draft for a caller who cannot read drafts, or a row
// outside reach answers as an id that names nothing, or the next page would
// say where the hidden row's value falls. The value's subquery binds reach
// from $4, where the page binds it too.
func (s *ContentStore) afterCursor(ctx context.Context, d dialect.Dialect, sc *domain.Schema, table string, sort ListSort, cursorID uuid.UUID, drafts bool, reach core.RowReach) (valued, null string, err error) {
	qcol := d.QuoteIdentifier(sort.Column)
	visible := softDeleteWhere(sc) + draftWhere(sc, "c", drafts)
	reached, bound := s.reachWhere(ctx, reach, "c", 3)
	row, err := s.pool.QueryRow(ctx, fmt.Sprintf(
		`SELECT CASE WHEN c.%s IS NULL THEN 1 ELSE 0 END FROM %s c WHERE c.id = $1 AND c.tenant_id = $2%s`, qcol, table, visible+reached),
		append([]any{cursorID, tenant.ID(ctx)}, bound...)...)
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
	reached, _ = s.reachWhere(ctx, reach, "c", 4)
	value := fmt.Sprintf("(SELECT c.%s FROM %s c WHERE c.id = $3 AND c.tenant_id = $2%s)", qcol, table, visible+reached)
	valued = fmt.Sprintf("%s %s= %s AND (%s %s %s OR r.id %s $3)", col, cmp, value, col, cmp, value, cmp)
	if systemTimestamp(sort.Column) {
		return valued, "", nil
	}
	return valued, col + " IS NULL", nil
}
