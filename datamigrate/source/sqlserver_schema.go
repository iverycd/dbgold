package source

import (
	"context"
	"database/sql"
	"strings"
)

// WithSQLServerSchema binds a newly opened source reader to one schema in its
// current database. Keep the concrete reader (and its optional capabilities),
// but never share a previously prepared table-ID cache between schemas. The
// returned reader owns the same DB handle; close only the returned reader.
func WithSQLServerSchema(reader Reader, schema string) Reader {
	if schema == "" {
		if r, ok := reader.(interface{ sqlServerBase() *SQLServerReader }); !ok || r.sqlServerBase().schema == "" {
			return reader
		}
	}
	bind := func(base *SQLServerReader) *SQLServerReader {
		bound := *base
		bound.schema = schema
		return &bound
	}
	switch r := reader.(type) {
	case *SQLServerReader:
		return bind(r)
	case *SQLServerDamengReader:
		return &SQLServerDamengReader{bind(r.SQLServerReader)}
	case *SQLServerOracleReader:
		return &SQLServerOracleReader{&SQLServerDamengReader{bind(r.SQLServerReader)}}
	case *SQLServerMySQLReader:
		return WrapSQLServerForMySQL(bind(r.SQLServerReader))
	default:
		return reader
	}
}

// Legacy SQL Server sources read across schemas except the DM/Oracle
// adapters, whose existing contract is dbo. Never substitute the database.
func (r *SQLServerReader) MigrationSchema() string         { return r.schema }
func (r *SQLServerReader) sqlServerBase() *SQLServerReader { return r }
func (r *SQLServerDamengReader) MigrationSchema() string {
	if r.schema == "" {
		return "dbo"
	}
	return r.schema
}

func (r *SQLServerReader) tableName(table string) string {
	if r.schema == "" {
		return quoteMSSQL(table)
	}
	return quoteMSSQL(r.schema) + "." + quoteMSSQL(table)
}
func (r *SQLServerDamengReader) tableName(table string) string {
	return quoteMSSQL(r.MigrationSchema()) + "." + quoteMSSQL(table)
}

// The expression is a fixed catalog column, never user input. Bind the
// schema separately from positional table names and batched object IDs.
func (r *SQLServerReader) schemaFilter(column string) string {
	if r.schema == "" {
		return ""
	}
	return " AND " + column + "=SCHEMA_ID(@sourceSchema)"
}
func (r *SQLServerReader) schemaArgs(args ...any) []any {
	if r.schema != "" {
		return append(args, sql.Named("sourceSchema", r.schema))
	}
	return args
}

// DM and Oracle always scope their metadata, including legacy jobs.
func (r *SQLServerDamengReader) querySchema(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if r.schema == "" {
		query = strings.ReplaceAll(query, "@sourceSchema", "'dbo'")
	}
	return r.db.QueryContext(ctx, query, r.schemaArgs(args...)...)
}

func (r *SQLServerReader) ListTablesByName(ctx context.Context, names []string) ([]string, error) {
	return r.listTablesByName(ctx, names, false)
}

func (r *SQLServerDamengReader) ListTablesByName(ctx context.Context, names []string) ([]string, error) {
	base := *r.SQLServerReader
	base.schema = r.MigrationSchema()
	return base.listTablesByName(ctx, names, true)
}

func (r *SQLServerReader) listTablesByName(ctx context.Context, names []string, onlyUserTables bool) ([]string, error) {
	var out []string
	query := "SELECT t.name FROM sys.tables t WHERE t.type='U' AND t.name IN (@scope)" + r.schemaFilter("t.schema_id")
	if onlyUserTables {
		query += " AND t.is_ms_shipped=0"
	}
	err := querySQLServerBatches(ctx, r.db,
		query+" ORDER BY t.name",
		distinctSQLServerNames(names), func(rows *sql.Rows) error {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			out = append(out, name)
			return nil
		}, r.schemaArgs()...)
	return out, err
}
