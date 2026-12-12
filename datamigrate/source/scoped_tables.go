package source

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
)

// Explicit selections only need a catalog lookup for the requested names.
// Bind identifiers as values here. A case-insensitive catalog can return extra
// spellings, so the caller still applies the exact table filter.
func (r *MySQLReader) ListTablesByName(ctx context.Context, names []string) ([]string, error) {
	if r.snapshotTx != nil && r.snapshotTables != nil {
		return slices.DeleteFunc(slices.Clone(r.snapshotTables), func(name string) bool { return !slices.Contains(names, name) }), nil
	}
	return scopedSQLTables(ctx, r.queryContext, r.dbName, names,
		"SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE'", false)
}

func (r *OracleReader) ListTablesByName(ctx context.Context, names []string) ([]string, error) {
	return scopedSQLTables(ctx, r.db.QueryContext, r.owner, names,
		"SELECT TABLE_NAME FROM ALL_TABLES WHERE OWNER = :1", true)
}

func (r *DaMengReader) ListTablesByName(ctx context.Context, names []string) ([]string, error) {
	return scopedSQLTables(ctx, r.db.QueryContext, r.schema, names,
		"SELECT TABLE_NAME FROM ALL_TABLES WHERE OWNER = ?", false)
}

func scopedSQLTables(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), scope string, names []string, catalog string, oracle bool) ([]string, error) {
	var result []string
	for batch := range slices.Chunk(names, 500) {
		binds := make([]string, len(batch))
		args := make([]any, len(batch)+1)
		args[0] = scope
		for i, name := range batch {
			binds[i] = "?"
			if oracle {
				binds[i] = ":" + strconv.Itoa(i+2)
			}
			args[i+1] = name
		}
		rows, err := query(ctx, catalog+" AND TABLE_NAME IN ("+strings.Join(binds, ",")+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return nil, err
			}
			result = append(result, name)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	slices.Sort(result)
	return slices.Compact(result), nil
}

func (r *OscarReader) ListTablesByName(ctx context.Context, names []string) ([]string, error) {
	const catalog = "SELECT c.RELNAME FROM SYS_CLASS c JOIN SYS_NAMESPACE n ON n.OID=c.RELNAMESPACE WHERE n.NSPNAME=? AND c.RELKIND IN ('r','f')"
	var result []string
	// One schema and up to 255 table names fit a JDBC bridge parameter frame.
	for batch := range slices.Chunk(names, 255) {
		marks := strings.Repeat("?,", len(batch)-1) + "?"
		rows, err := r.query(ctx, catalog+" AND c.RELNAME IN ("+marks+")", append([]string{r.schema}, batch...)...)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			name, err := oscarSingleText([][]any{row})
			if err != nil {
				return nil, err
			}
			result = append(result, name)
		}
	}
	slices.Sort(result)
	return slices.Compact(result), nil
}
