package db

import (
	"context"
	"database/sql"
	"fmt"
	"math/bits"
	"strconv"
	"strings"

	"github.com/google/uuid"
	mssql "github.com/microsoft/go-mssqldb"

	"github.com/lyeve-labs/lyeve-core/internal/db/dialect"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
)

// bulkBatch is a bulk create's rows ready to bind: an id minted for each, and
// the rows grouped by the columns they set, because one multi-row INSERT
// names one column list.
type bulkBatch struct {
	ids    []uuid.UUID
	groups []bulkGroup
}

// bulkGroup is the rows of a batch that set the same columns, by their index
// in the batch, and the null each column binds on SQL Server.
type bulkGroup struct {
	cols  []string
	nulls []any
	rows  []int
	args  [][]any
}

// newBulkBatch binds every item. The ids are minted here on every dialect,
// so the rows a statement returns or reads back map to the items by id
// whatever order the database answers in.
func newBulkBatch(ctx context.Context, engine string, sc *domain.Schema, items []map[string]any) (*bulkBatch, error) {
	d := dialect.Must(engine)
	b := &bulkBatch{ids: make([]uuid.UUID, len(items))}
	byCols := map[string]int{}
	for i, data := range items {
		cols, args, err := buildInsert(sc, data, d)
		if err != nil {
			return nil, fmt.Errorf("bulk insert row: %w", err)
		}
		cols, args = appendStamps(ctx, sc, d, cols, args)
		b.ids[i] = uuid.New()
		key := strings.Join(cols, ",")
		g, ok := byCols[key]
		if !ok {
			g = len(b.groups)
			byCols[key] = g
			b.groups = append(b.groups, bulkGroup{cols: cols, nulls: bulkNulls(engine, sc, d, cols)})
		}
		b.groups[g].rows = append(b.groups[g].rows, i)
		b.groups[g].args = append(b.groups[g].args, args)
	}
	return b, nil
}

// bulkParamLimit is the most bind parameters one INSERT of a batch carries
// when its rows allow it.
// PostgreSQL and MySQL take 65,535. SQL Server takes 2,100, but the time it
// spends on a call's parameters grows faster than their count: an INSERT of
// 2,048 took 131 ms and one of 512 took 12 ms, while the server reported
// 5 ms and 1 ms of execution. 512 keeps a batch to a few statements.
func bulkParamLimit(engine string) int {
	if engine == "mssql" {
		return 512
	}
	return 65535
}

// bulkMaxRows caps one INSERT under SQL Server's limit of 1,000 rows in a
// VALUES list.
const bulkMaxRows = 512

// bulkStatementRows is how many of n pending rows of perRow parameters each
// the next INSERT carries: the largest power of two that fits the dialect's
// parameter budget, and one row when a row alone is wider than it. A
// dialect that caches a plan or a prepared statement per statement text then
// holds at most ten texts for the insert and ten for the read-back, whatever
// the batch sizes. SQL Server compiled a plan per text, and pgx prepares one
// per text on each connection.
func bulkStatementRows(engine string, n, perRow int) int {
	fit := max(1, min(n, bulkParamLimit(engine)/perRow, bulkMaxRows))
	return 1 << (bits.Len(uint(fit)) - 1)
}

// bulkArg is v as the statement binds it in a column whose null is null. On
// SQL Server a string goes as nvarchar(max): the driver declares a string
// as nvarchar of its own length, and the server caches a plan per
// declaration, so every mix of value lengths compiled a plan of its own.
func bulkArg(engine string, v, null any) any {
	switch v := v.(type) {
	case nil:
		if null != nil {
			return null
		}
	case string:
		if engine == "mssql" {
			return mssql.NVarCharMax(v)
		}
	}
	return v
}

// bulkNulls is the null each of cols binds on SQL Server, declared as the
// column's values are, and nil elsewhere. The driver declares a bare nil as
// nvarchar(1), so every mix of null positions compiled a plan of its own. A
// column whose values are text keeps the bare nil, because the driver has no
// null it declares as nvarchar(max), so nulls in text fields still add plans.
// The values of a number column are text too, and its null is an empty one,
// which bulkTuple turns into NULL. No caller's number is an empty text, because
// bindContentValue refuses it.
func bulkNulls(engine string, sc *domain.Schema, d dialect.Dialect, cols []string) []any {
	if engine != "mssql" {
		return nil
	}
	types := make(map[string]string, len(sc.Fields))
	for _, f := range sc.Fields {
		types[d.QuoteIdentifier(fieldColumn(f))] = f.FieldType
	}
	nulls := make([]any, len(cols))
	for i, col := range cols {
		switch types[col] {
		case "integer":
			nulls[i] = sql.NullInt64{}
		case "number":
			nulls[i] = mssql.NVarCharMax("")
		case "boolean":
			nulls[i] = sql.NullBool{}
		case "datetime":
			nulls[i] = sql.NullTime{}
		}
	}
	return nulls
}

// insertBatch writes b in the transaction ctx carries and returns each row
// as a read returns it, by id. PostgreSQL returns the rows from the INSERT.
// MySQL and SQL Server read each statement's rows back in one SELECT, since
// MySQL has no RETURNING and SQL Server's OUTPUT cannot build the data object
// the read path builds. One INSERT and one SELECT per row took 6 ms a row on
// MySQL and 12 to 16 ms a row on SQL Server, so a 500-row batch came close
// to the server's write timeout.
func (s *ContentStore) insertBatch(ctx context.Context, sc *domain.Schema, schemaName, table string, b *bulkBatch) (map[uuid.UUID]*domain.Content, error) {
	engine := s.pool.Engine()
	tenantID := bulkArg(engine, tenant.ID(ctx), nil)
	tenantCol := dialect.Must(engine).QuoteIdentifier(TenantColumnName)
	written := make(map[uuid.UUID]*domain.Content, len(b.ids))
	for _, g := range b.groups {
		cols := append([]string{"id", tenantCol}, g.cols...)
		for start := 0; start < len(g.rows); {
			n := bulkStatementRows(engine, len(g.rows)-start, len(cols))
			ids := make([]any, n)
			args := make([]any, 0, n*len(cols))
			tuples := make([]string, n)
			for k := range n {
				row := g.rows[start+k]
				ids[k] = b.ids[row]
				args = append(args, b.ids[row], tenantID)
				for c, v := range g.args[start+k] {
					var null any
					if g.nulls != nil {
						null = g.nulls[c]
					}
					args = append(args, bulkArg(engine, v, null))
				}
				tuples[k] = bulkTuple(k*len(cols)+1, len(cols), g.nulls)
			}
			if err := s.insertBulkRows(ctx, sc, schemaName, table, cols, tuples, args, ids, tenantID, written); err != nil {
				return nil, err
			}
			start += n
		}
	}
	return written, nil
}

// bulkTuple is one row of a VALUES list: n placeholders numbered from first,
// the last ones for the columns nulls describes. SQL Server gives each column
// of the list one type, so a number is cast to its column's there.
func bulkTuple(first, n int, nulls []any) string {
	params := make([]string, n)
	for i := range params {
		params[i] = "$" + strconv.Itoa(first+i)
	}
	for i, null := range nulls {
		if _, ok := null.(mssql.NVarCharMax); ok {
			p := &params[n-len(nulls)+i]
			*p = "CAST(NULLIF(" + *p + ", '') AS NUMERIC(38,10))"
		}
	}
	return "(" + strings.Join(params, ", ") + ")"
}

// insertBulkRows runs one multi-row INSERT and adds the rows it wrote to
// written.
func (s *ContentStore) insertBulkRows(ctx context.Context, sc *domain.Schema, schemaName, table string, cols, tuples []string, args, ids []any, tenantID any, written map[uuid.UUID]*domain.Content) error {
	engine := s.pool.Engine()
	values := strings.Join(tuples, ", ")
	var query string
	var queryArgs []any
	if engine == "postgres" {
		query = fmt.Sprintf(`INSERT INTO %s AS r (%s) VALUES %s RETURNING %s`,
			table, strings.Join(cols, ", "), values, writtenRowColumns(engine, sc))
		queryArgs = args
	} else {
		if _, err := s.pool.Exec(ctx,
			fmt.Sprintf(`INSERT INTO %s (%s) VALUES %s`, table, strings.Join(cols, ", "), values),
			args...,
		); err != nil {
			return fmt.Errorf("bulk insert row: %w", err)
		}
		from, option := table+" r", ""
		if engine == "mssql" {
			// Without KEEPFIXED PLAN SQL Server compiled the read-back again
			// each time the rows a batch adds moved the table's statistics,
			// which cost more than the read itself. The hint keeps the first
			// plan, and a first plan compiled on a small table scans it, or
			// seeks the (tenant_id, created_at) index and looks up each row.
			// INDEX(1) names the clustered primary key, which every content
			// table has on id, so FORCESEEK makes the kept plan a seek on it.
			// The table is shared by every tenant with a type of that name: a
			// kept scan read 4,583 pages at 400,000 rows and a kept tenant
			// index seek 1,618 at 300,000, where the key seek read 256.
			from, option = table+" r WITH (FORCESEEK, INDEX(1))", " OPTION (KEEPFIXED PLAN)"
		}
		query = fmt.Sprintf(`SELECT %s FROM %s WHERE tenant_id = $1 AND id IN (%s)%s`,
			writtenRowColumns(engine, sc), from, numberedPlaceholders(2, len(ids)), option)
		queryArgs = append([]any{tenantID}, ids...)
	}
	rows, err := s.pool.Query(ctx, query, queryArgs...)
	if err != nil {
		return fmt.Errorf("bulk insert row: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		c, err := scanWrittenRow(engine, rows, schemaName, sc)
		if err != nil {
			return fmt.Errorf("bulk insert row scan: %w", err)
		}
		written[c.ID] = c
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("bulk insert row: %w", err)
	}
	return nil
}

// numberedPlaceholders is n placeholders numbered from first.
func numberedPlaceholders(first, n int) string {
	p := make([]string, n)
	for i := range p {
		p[i] = "$" + strconv.Itoa(first+i)
	}
	return strings.Join(p, ", ")
}
