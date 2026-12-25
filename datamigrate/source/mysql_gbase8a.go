package source

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"

	"dbgold/datamigrate/validation"
)

// GBase8aTable reads just one logical root. Keep generated columns in the
// projection: the 8a plan can materialize their source values on the target.
func (r *MySQLReader) GBase8aTable(ctx context.Context, table string) (*TableDDLInfo, error) {
	info, err := r.oracleTableInfo(ctx, table)
	if err != nil {
		return nil, err
	}
	if len(info.Columns) == 0 {
		return nil, fmt.Errorf("MySQL 表 %s 没有可见的列定义", table)
	}
	if err := r.loadMySQLSpatialSRIDs(ctx, info); err != nil {
		return nil, err
	}
	comments, err := r.GetCommentsForTables(ctx, []string{table})
	if err != nil {
		return nil, fmt.Errorf("读取 MySQL 表 %s 的注释: %w", table, err)
	}
	byName := make(map[string]string, len(comments))
	for _, c := range comments {
		byName[c.ColumnName] = c.Comment
	}
	info.Comment = byName[""]
	for i := range info.Columns {
		info.Columns[i].Comment = byName[info.Columns[i].Name]
	}
	info.Partition, err = r.PartitionMetadata(ctx, table)
	return info, err
}

func (r *MySQLReader) GBase8aForeignKeys(ctx context.Context, table string) ([]FKInfo, error) {
	if table == "" {
		return nil, fmt.Errorf("读取 MySQL 外键需要指定源表")
	}
	return r.mysqlForeignKeysInScope(ctx, true, table)
}

// Qualify ordinary tables exactly as the row stream, even when the selected
// source database differs from the connection default.
func (r *MySQLReader) GBase8aLeafCounts(ctx context.Context, table string, spec *PartitionSpec) (map[string]int64, error) {
	if spec != nil {
		return r.CountPartitionRows(ctx, table, spec)
	}
	var n int64
	err := r.queryRowContext(ctx, "SELECT COUNT(*) FROM "+mysqlOracleIdent(r.dbName)+"."+mysqlOracleIdent(table)).Scan(&n)
	if err != nil {
		return nil, err
	}
	return map[string]int64{"": n}, nil
}

// An explicit binary-protocol SELECT preserves FLOAT/DOUBLE as stored. Avoid
// parseTime's normalization of partial zero dates, numeric formatting of
// unsigned BIGINTs and the generic reader's stripping of embedded NUL bytes.
// Geometry remains the original MySQL bytes, including its SRID prefix.
func gbase8aProjection(c ColumnInfo) string {
	q := mysqlOracleIdent(c.Name)
	switch strings.ToLower(c.DataType) {
	case "date", "datetime", "timestamp", "time", "year", "bigint", "decimal", "numeric":
		return "CAST(" + q + " AS CHAR) AS " + q
	case "enum", "set":
		// Distinguish ordinal zero from a declared empty ENUM label. The
		// separator is unambiguous because the ordinal is an unsigned integer.
		return "CONCAT(CAST(" + q + " AS UNSIGNED),X'00',CONVERT(" + q + " USING utf8mb4)) AS " + q
	}
	return q
}

func gbase8aLabels(cols []ColumnInfo, labels []int, rows [][]any) error {
	for _, row := range rows {
		for _, i := range labels {
			if row[i] == nil {
				continue
			}
			raw, ok := row[i].([]byte)
			if text, isString := row[i].(string); isString {
				raw, ok = []byte(text), true
			}
			n, label, found := bytes.Cut(raw, []byte{0})
			ordinal, err := strconv.ParseUint(string(n), 10, 64)
			if !ok || !found || err != nil {
				return fmt.Errorf("列 %s 的 MySQL 枚举序号不可识别", cols[i].Name)
			}
			if strings.EqualFold(cols[i].DataType, "enum") && ordinal == 0 {
				return fmt.Errorf("列 %s 存在非法 ENUM 序号 0，无法无损保留", cols[i].Name)
			}
			if strings.EqualFold(cols[i].DataType, "set") && ordinal != 0 && len(label) == 0 {
				return fmt.Errorf("列 %s 的 SET 空标签与空集合无法区分", cols[i].Name)
			}
			row[i] = label
		}
	}
	return nil
}

// StreamGBase8aRows scans exactly the requested columns in one cursor. An
// empty partition selects the whole table. Read and preflight use this same
// representation, including invisible columns and the full fractional scale.
func (r *MySQLReader) StreamGBase8aRows(ctx context.Context, table, partition string, columns []ColumnInfo,
	batchSize int, consume func([][]any) error) error {
	if table == "" || len(columns) == 0 || batchSize <= 0 || consume == nil || r.snapshotTx != nil {
		return fmt.Errorf("表 %s 的 MySQL → GBase 8a 读取参数或事务状态无效", table)
	}
	exprs := make([]string, len(columns))
	var labels []int
	var timestamp bool
	for i, col := range columns {
		exprs[i] = gbase8aProjection(col)
		switch strings.ToLower(col.DataType) {
		case "enum", "set":
			labels = append(labels, i)
		case "timestamp":
			timestamp = true
		}
	}
	query := "SELECT " + strings.Join(exprs, ",") + " FROM " + mysqlOracleIdent(r.dbName) + "." + mysqlOracleIdent(table)
	if partition != "" {
		query += " PARTITION (" + mysqlOracleIdent(partition) + ")"
	}
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if timestamp {
		restore, err := validation.MySQLReadUTC(ctx, conn)
		if err != nil {
			return err
		}
		defer restore()
	}
	stmt, err := conn.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer stmt.Close()
	rows, err := stmt.QueryContext(ctx)
	if err != nil {
		return err
	}
	return readNativeMySQLRows(ctx, rows, columns, nil, batchSize, func(_, _ []string, batch [][]any) error {
		if len(labels) != 0 {
			if err := gbase8aLabels(columns, labels, batch); err != nil {
				return err
			}
		}
		return consume(batch)
	})
}
