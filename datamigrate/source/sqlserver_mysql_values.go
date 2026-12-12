package source

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// ValidateSQLServerMySQLValues checks only value-dependent loss. All loss
// predicates use a single scan and stop at the first offending row. The SQL
// contains quoted catalog identifiers and constants, never a source value.
func (r *SQLServerMySQLReader) ValidateSQLServerMySQLValues(ctx context.Context, name string, precision map[string]int64) error {
	info, err := r.GetTableDDLInfo(ctx, name)
	if err != nil {
		return err
	}
	var predicates, cases, reasons []string
	add := func(condition, reason string) {
		predicates = append(predicates, condition)
		reasons = append(reasons, reason)
		cases = append(cases, fmt.Sprintf("WHEN %s THEN %d", condition, len(reasons)))
	}
	for _, c := range info.Columns {
		col := quoteMSSQL(c.Name)
		kind := strings.ToLower(c.DataType)
		switch kind {
		case "decimal", "numeric", "money", "smallmoney":
			if scale, ok := precision[c.Name]; ok {
				if scale < 0 || scale > 30 {
					return fmt.Errorf("列 %s 的目标数值精度 %d 无效", c.Name, scale)
				}
				// ROUND(...,1) truncates instead of rounding up into overflow.
				add(fmt.Sprintf("ROUND(%s,%d,1) <> %s", col, scale, col), fmt.Sprintf("列 %s 的小数无法按 MySQL 目标精度 %d 无损写入", c.Name, scale))
			}
			continue
		case "datetimeoffset":
			add(col+" IS NOT NULL", fmt.Sprintf("列 %s 含 DATETIMEOFFSET 值，MySQL 无法保留时区偏移", c.Name))
			continue
		case "date", "datetime2":
			add("YEAR("+col+") < 1000", fmt.Sprintf("列 %s 含早于 1000 年的日期，超出 MySQL 日期范围", c.Name))
			if kind == "date" {
				continue
			}
		case "time", "datetime":
		default:
			continue
		}
		p, hasPrecision := precision[c.Name]
		if !hasPrecision {
			p = 6
		}
		if p < 0 || p > 6 {
			return fmt.Errorf("列 %s 的目标时间精度 %d 无效", c.Name, p)
		}
		if c.DateTimePrecision <= p || kind == "datetime" && p >= 3 {
			continue
		}
		// DATETIME has a 3-digit SQL Server display/driver representation.
		// For TIME and DATETIME2 use nanoseconds to detect a nonzero 7th digit.
		datepart, unit := "nanosecond", 9
		if kind == "datetime" {
			datepart, unit = "millisecond", 3
		}
		step := "1" + strings.Repeat("0", unit-int(p))
		add("DATEPART("+datepart+","+col+") % "+step+" <> 0",
			fmt.Sprintf("列 %s 的小数秒无法按 MySQL 目标精度 %d 无损写入", c.Name, p))
	}
	if len(predicates) == 0 {
		return nil
	}
	t, err := r.table(ctx, name)
	if err != nil {
		return err
	}
	query := "SELECT TOP (1) CASE " + strings.Join(cases, " ") + " END FROM " + t.qualified() + " WHERE " + strings.Join(predicates, " OR ")
	var issue int
	err = r.db.QueryRowContext(ctx, query).Scan(&issue)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取 SQL Server 表 %s 的时间值: %w", t.qualified(), err)
	}
	if issue < 1 || issue > len(reasons) {
		return fmt.Errorf("SQL Server 表 %s 的时间值检查结果无效", t.qualified())
	}
	return fmt.Errorf("SQL Server 表 %s 的%s", t.qualified(), reasons[issue-1])
}

// ListViewNames is used by the picker before any definitions are selected.
func (r *SQLServerMySQLReader) ListViewNames(ctx context.Context) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT DISTINCT name FROM sys.views WHERE is_ms_shipped=0 ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// SQLServerMySQLViews leaves T-SQL literals, comments and identifiers intact.
// Only requested views are inspected, including encrypted/unreadable objects.
func (r *SQLServerMySQLReader) SQLServerMySQLViews(ctx context.Context, names []string) ([]ViewInfo, error) {
	const query = `SELECT v.name,m.definition FROM sys.views v
 LEFT JOIN sys.sql_modules m ON m.object_id=v.object_id
 WHERE v.is_ms_shipped=0 AND v.name IN (@scope) ORDER BY v.name,v.schema_id`
	names = distinctSQLServerNames(names)
	byName := make(map[string]ViewInfo, len(names))
	err := querySQLServerMySQLBatches(ctx, r.db, query, names, func(rows *sql.Rows) error {
		var v ViewInfo
		var def sql.NullString
		if err := rows.Scan(&v.ViewName, &def); err != nil {
			return err
		}
		switch {
		case byName[v.ViewName].ViewName != "":
			v.Unsupported = "SQL Server 视图的 schema 身份不唯一"
		case !def.Valid || strings.TrimSpace(def.String) == "":
			v.Unsupported = "SQL Server 视图定义不可读取或已加密"
		default:
			v.Definition = def.String
		}
		byName[v.ViewName] = v
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out []ViewInfo
	for _, name := range names {
		if v, found := byName[name]; found {
			out = append(out, v)
		}
	}
	return out, nil
}
