package datamigrate

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"dbgold/datamigrate/source"
)

// Append uses the actual column domain on both sides. In particular, ordinal
// ENUM/SET values and generated expressions cannot be checked by type family
// or by the number of columns alone.
type nativeAppendColumn struct {
	name, declaration, charset, collation, extra, expression, nullable string
}

func nativeAppendColumns(ctx context.Context, db *sql.DB, schema, table string, checkNull bool) ([]nativeAppendColumn, error) {
	query := "SELECT COLUMN_NAME,COLUMN_TYPE,COALESCE(CHARACTER_SET_NAME,''),COALESCE(COLLATION_NAME,''),EXTRA,COALESCE(GENERATION_EXPRESSION,'')"
	if checkNull {
		query += ",IS_NULLABLE"
	}
	rows, err := db.QueryContext(ctx, query+" FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? ORDER BY ORDINAL_POSITION", schema, table)
	if err != nil {
		return nil, fmt.Errorf("读取 MySQL 表 %s.%s 追加列定义: %w", schema, table, err)
	}
	defer rows.Close()
	var columns []nativeAppendColumn
	for rows.Next() {
		var c nativeAppendColumn
		fields := []any{&c.name, &c.declaration, &c.charset, &c.collation, &c.extra, &c.expression}
		if checkNull {
			fields = append(fields, &c.nullable)
		}
		if err := rows.Scan(fields...); err != nil {
			return nil, err
		}
		columns = append(columns, c)
	}
	return columns, rows.Err()
}

var nativeAppendDisplayWidth = regexp.MustCompile(`^(tinyint|smallint|mediumint|int|bigint|year)\([0-9]+\)( unsigned)?$`)

func nativeAppendType(decl string) string {
	// COLUMN_TYPE is canonical MySQL output. Preserve all literal case,
	// escaping and member order, including case-sensitive ENUM labels.
	return nativeAppendDisplayWidth.ReplaceAllString(decl, "$1$2")
}

func nativeGeneratedStorage(extra string) string {
	upper := strings.ToUpper(extra)
	for _, kind := range []string{"VIRTUAL GENERATED", "STORED GENERATED"} {
		if strings.Contains(upper, kind) {
			return kind
		}
	}
	return ""
}

// Normalize identifiers only. In a generated expression the text of a JSON
// path or string constant can be case sensitive even on a CI connection.
func nativeAppendExpression(expr string, lower bool) ([]string, error) {
	tokens, err := nativeDDLTokens(expr, 80499, 80499)
	if err != nil {
		return nil, err
	}
	var parts []string
	for _, t := range tokens {
		v := t.value
		if t.kind == 'q' && lower {
			v = strings.ToLower(v)
		}
		if t.kind == 'w' {
			v = strings.ToLower(v)
			if v == "_utf8" {
				v = "_utf8mb3"
			}
		}
		parts = append(parts, string(t.kind)+v)
	}
	return parts, nil
}

func checkNativeAppendColumn(src, dst nativeAppendColumn, planned nativeMySQLColumn, lower, checks bool) error {
	if src.name != planned.Name || dst.name != planned.TargetName {
		return fmt.Errorf("目标列名或顺序与映射不一致，预期 %s，实际 %s", planned.TargetName, dst.name)
	}
	if nativeAppendType(src.declaration) != nativeAppendType(dst.declaration) {
		return fmt.Errorf("目标列 %s 的类型 %s 与源列 %s 不兼容", dst.name, dst.declaration, src.declaration)
	}
	if nativeCharset(src.charset, "8.0") != nativeCharset(dst.charset, "8.0") || nativeCharset(src.collation, "8.0") != nativeCharset(dst.collation, "8.0") {
		return fmt.Errorf("目标列 %s 的字符集或排序规则与源列不一致", dst.name)
	}
	if checks && src.nullable == "YES" && dst.nullable == "NO" {
		return fmt.Errorf("目标列 %s 存在额外 NOT NULL 约束", dst.name)
	}
	if strings.Contains(strings.ToUpper(src.extra), "AUTO_INCREMENT") != strings.Contains(strings.ToUpper(dst.extra), "AUTO_INCREMENT") {
		return fmt.Errorf("目标列 %s 的 AUTO_INCREMENT 属性与源列不一致", dst.name)
	}
	if nativeGeneratedStorage(src.extra) != nativeGeneratedStorage(dst.extra) ||
		planned.Generated != (nativeGeneratedStorage(src.extra) != "") ||
		planned.Generated != (src.expression != "") || planned.Generated != (dst.expression != "") {
		return fmt.Errorf("目标列 %s 的生成列定义与源列不一致", dst.name)
	}
	if planned.Generated {
		sourceExpr, err := nativeAppendExpression(src.expression, lower)
		if err != nil {
			return fmt.Errorf("源生成列 %s: %w", src.name, err)
		}
		targetExpr, err := nativeAppendExpression(dst.expression, false)
		if err != nil {
			return fmt.Errorf("目标生成列 %s: %w", dst.name, err)
		}
		if !slices.Equal(sourceExpr, targetExpr) {
			return fmt.Errorf("目标生成列 %s 的表达式与源列不一致", dst.name)
		}
	}
	return nil
}

func (m *Migrator) checkNativeAppend(ctx context.Context, t *nativeMySQLTable) error {
	n := m.mysqlNative
	if n == nil || t == nil || t.ddl == nil || len(t.Columns) == 0 || len(t.Columns) != len(t.ddl.Columns) {
		return fmt.Errorf("缺少完整的 MySQL 追加列计划")
	}
	// The partition compiler checks both routing and leaf baseline for a
	// partitioned source. Ordinary tables must not append into a partitioned
	// target without a plan.
	if !t.ddl.Partitioned {
		var rows, parts int
		err := n.dst.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(PARTITION_NAME) FROM information_schema.PARTITIONS WHERE TABLE_SCHEMA=? AND TABLE_NAME=?", n.to.schema, t.Target).Scan(&rows, &parts)
		if err != nil {
			return fmt.Errorf("读取目标表 %s 分区状态: %w", t.Target, err)
		}
		if rows != 1 || parts != 0 {
			return fmt.Errorf("目标表 %s 的分区状态与源普通表不一致", t.Target)
		}
	}
	checks := !m.cfg.skipTargetConstraintChecks()
	src, err := nativeAppendColumns(ctx, n.src, n.from.schema, t.SourceTable, checks)
	if err != nil {
		return err
	}
	if len(src) != len(t.Columns) {
		return fmt.Errorf("源表 %s 列数在预检中发生变化", t.SourceTable)
	}
	dst, err := nativeAppendColumns(ctx, n.dst, n.to.schema, t.Target, checks)
	if err != nil {
		return err
	}
	if len(src) != len(dst) {
		return fmt.Errorf("目标表 %s 列数与源表不符，源=%d 目标=%d", t.Target, len(src), len(dst))
	}
	spatial := &source.TableDDLInfo{TableName: t.Target}
	for i, c := range t.Columns {
		if c.Name != src[i].name || c.FormattedType != "" && c.FormattedType != src[i].declaration || nativeGeneratedStorage(c.Extra) != nativeGeneratedStorage(src[i].extra) {
			return fmt.Errorf("源表 %s 第 %d 列在预检中发生变化", t.SourceTable, i+1)
		}
		if err = checkNativeAppendColumn(src[i], dst[i], t.ddl.Columns[i], m.cfg.LowerCaseNames, checks); err != nil {
			return err
		}
		if _, ok := source.MySQLSpatialSubtype(c.DataType); ok {
			spatial.Columns = append(spatial.Columns, source.ColumnInfo{Name: dst[i].name, DataType: c.DataType})
		}
	}
	if len(spatial.Columns) > 0 {
		if err = source.LoadMySQLSpatialSRIDs(ctx, n.dst, n.to.schema, spatial); err != nil {
			return err
		}
		for i, j := 0, 0; i < len(t.Columns); i++ {
			c := t.Columns[i]
			if _, ok := source.MySQLSpatialSubtype(c.DataType); !ok {
				continue
			}
			actual := spatial.Columns[j]
			j++
			if (c.SpatialSRID == nil) != (actual.SpatialSRID == nil) || c.SpatialSRID != nil && *c.SpatialSRID != *actual.SpatialSRID {
				return fmt.Errorf("目标空间列 %s 的 SRID 定义与源列不一致", actual.Name)
			}
		}
	}
	if !checks {
		return nil
	}
	actual, err := nativeShowCreate(ctx, n.dst, n.to.schema, t.Target)
	if err != nil {
		return err
	}
	targetDDL, err := planNativeMySQLDDL(actual, n.to.schema, n.to.schema, t.Target, n.to.version, n.to.version, false)
	if err != nil {
		return fmt.Errorf("读取目标表 %s 已有约束: %w", t.Target, err)
	}
	return checkNativeAppendConstraints(t.ddl, targetDDL)
}

// Only constraints already present on the target affect an append. Do not
// require uninstalled keys or CHECKs to exist before an object-only retry.
func checkNativeAppendConstraints(src, dst *nativeMySQLDDL) error {
	for _, idx := range dst.Indexes {
		if idx.Unique && !slices.ContainsFunc(src.Indexes, func(x nativeMySQLIndex) bool { return x.Unique && x.SQL == idx.SQL }) {
			return fmt.Errorf("目标已有主键或唯一索引 %s 与源表不兼容", idx.Name)
		}
	}
	for _, check := range dst.Checks {
		if !slices.ContainsFunc(src.Checks, func(x nativeMySQLCheck) bool { return x.SQL == check.SQL }) {
			return fmt.Errorf("目标已有 CHECK 约束 %s 与源表不兼容", check.Name)
		}
	}
	for _, fk := range dst.ForeignKeys {
		if !slices.ContainsFunc(src.ForeignKeys, func(x nativeMySQLForeignKey) bool { return x.SQL == fk.SQL }) {
			return fmt.Errorf("目标已有外键 %s 的列、引用关系或动作与源表不兼容", fk.Name)
		}
	}
	return nil
}
