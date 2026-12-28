package source

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// FirstMySQLEmptyColumn checks all at-risk columns in a single source scan.
// Use the snapshot transaction when present. MySQL string equality can ignore
// trailing spaces, so compare the actual byte length instead.
func (r *MySQLReader) FirstMySQLEmptyColumn(ctx context.Context, table string, columns []string) (string, error) {
	if len(columns) == 0 {
		return "", nil
	}
	var cases, predicates []string
	for i, name := range columns {
		predicate := "OCTET_LENGTH(" + mysqlOracleIdent(name) + ")=0"
		cases = append(cases, fmt.Sprintf("WHEN %s THEN %d", predicate, i))
		predicates = append(predicates, predicate)
	}
	query := "SELECT CASE " + strings.Join(cases, " ") + " END FROM " + mysqlOracleIdent(r.dbName) + "." + mysqlOracleIdent(table) +
		" WHERE " + strings.Join(predicates, " OR ") + " LIMIT 1"
	var i int
	err := r.queryRowContext(ctx, query).Scan(&i)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if i < 0 || i >= len(columns) {
		return "", fmt.Errorf("空串检查返回无效列序号 %d", i)
	}
	return columns[i], nil
}
