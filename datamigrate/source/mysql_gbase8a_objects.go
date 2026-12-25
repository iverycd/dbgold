package source

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"dbgold/datamigrate/sqlsyntax"
)

func (r *MySQLReader) CheckGBase8aSource(ctx context.Context) (string, error) {
	var v, comment string
	if err := r.queryRowContext(ctx, "SELECT VERSION(), @@version_comment").Scan(&v, &comment); err != nil {
		return "", fmt.Errorf("读取 MySQL 版本失败: %w", err)
	}
	if !supportedTriggerMySQLServer(v, comment) {
		return "", fmt.Errorf("GBase 8a 迁移支持官方 MySQL 5.7、8.0、8.4，当前为 %s %s", v, comment)
	}
	return v, nil
}

// Read the live allocation option from SHOW CREATE, not the potentially
// stale AUTO_INCREMENT column in MySQL 8's information_schema.TABLES.
func (r *MySQLReader) GBase8aAutoValues(ctx context.Context, table, column, ddl string) (low, high, next string, err error) {
	id, err := r.mysqlIdentityMetadata(ctx, table, column, ddl)
	if err != nil {
		return "", "", "", err
	}
	if !id.unique {
		return "", "", "", fmt.Errorf("缺少独立唯一键，无法安全续号")
	}
	q := sqlsyntax.QuoteIdent
	var lo, hi sql.NullString
	query := "SELECT CAST(MIN(" + q(column) + ") AS CHAR), CAST(MAX(" + q(column) + ") AS CHAR) FROM " + q(r.dbName) + "." + q(table)
	if err = r.queryRowContext(ctx, query).Scan(&lo, &hi); err != nil {
		return "", "", "", err
	}
	return lo.String, hi.String, id.next, nil
}

type GBase8aRoutine struct{ Kind, Name string }

// Restrict discovery to the selected names and kinds before reading any SQL.
func (r *MySQLReader) GBase8aRoutines(ctx context.Context, names []string, functions, procedures bool) ([]GBase8aRoutine, error) {
	if !functions && !procedures {
		return nil, nil
	}
	args := []any{r.dbName}
	query := "SELECT ROUTINE_TYPE, ROUTINE_NAME FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA=?"
	if !functions {
		query += " AND ROUTINE_TYPE='PROCEDURE'"
	} else if !procedures {
		query += " AND ROUTINE_TYPE='FUNCTION'"
	}
	if len(names) > 0 {
		query += " AND ROUTINE_NAME IN (" + strings.Repeat("?,", len(names)-1) + "?)"
		for _, name := range names {
			args = append(args, name)
		}
	}
	rows, err := r.queryContext(ctx, query+" ORDER BY ROUTINE_TYPE,ROUTINE_NAME", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GBase8aRoutine
	for rows.Next() {
		var obj GBase8aRoutine
		if err := rows.Scan(&obj.Kind, &obj.Name); err != nil {
			return nil, err
		}
		out = append(out, obj)
	}
	return out, rows.Err()
}

// The definition is NULL when the caller can see a routine but lacks the
// privileges to read it. Never treat a missing definition as an empty body.
func (r *MySQLReader) GBase8aObjectDDL(ctx context.Context, kind, name string) (string, error) {
	if kind != "VIEW" && kind != "FUNCTION" && kind != "PROCEDURE" {
		return "", fmt.Errorf("不支持的 MySQL 对象类型 %q", kind)
	}
	query := "SHOW CREATE " + kind + " " + sqlsyntax.QuoteIdent(r.dbName) + "." + sqlsyntax.QuoteIdent(name)
	rows, err := r.queryContext(ctx, query)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	fields, err := rows.Columns()
	if err != nil {
		return "", err
	}
	if rows.Next() {
		values := make([]sql.NullString, len(fields))
		dest := make([]any, len(fields))
		for i := range fields {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return "", err
		}
		for i, field := range fields {
			if strings.EqualFold(field, "Create "+kind) && values[i].String != "" {
				return values[i].String, nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("无法读取 %s %s 的源定义，请检查 SHOW CREATE 权限", kind, name)
}

// GBase8aAutoRow fetches only the potentially overflowing fields on a known
// unique identity row. Compare exact numbers even for IDs above 2^53.
func (r *MySQLReader) GBase8aAutoRow(ctx context.Context, table, id, high string, columns []ColumnInfo) ([]any, error) {
	q := sqlsyntax.QuoteIdent
	exprs := make([]string, len(columns))
	values, dest := make([]any, len(columns)), make([]any, len(columns))
	for i, c := range columns {
		exprs[i] = "CAST(" + q(c.Name) + " AS CHAR)"
		dest[i] = &values[i]
	}
	query := "SELECT " + strings.Join(exprs, ",") + " FROM " + q(r.dbName) + "." + q(table) +
		" WHERE " + q(id) + "=CAST(? AS DECIMAL(20,0))"
	err := r.queryRowContext(ctx, query, high).Scan(dest...)
	return values, err
}
