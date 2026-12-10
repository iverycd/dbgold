package target

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
)

const xuguTableCatalog = ` FROM ALL_TABLES t JOIN ALL_SCHEMAS s ON s.DB_ID=t.DB_ID AND s.SCHEMA_ID=t.SCHEMA_ID `
const xuguTableFilter = ` WHERE s.DB_ID=CURRENT_DB_ID AND s.SCHEMA_NAME=? AND t.TABLE_NAME=? AND t.TABLE_TYPE IN (0,1)`
const xuguTableExists = `SELECT COUNT(*)` + xuguTableCatalog + xuguTableFilter
const xuguColumnCatalog = `SELECT c.COL_NAME,c.TYPE_NAME,c.SCALE,c."VARYING",c.NOT_NULL,c.IS_SERIAL,c.IS_VIRTUAL,c.TIMESTAMP_T,c.DEF_VAL,c.COL_NO,c.ON_NULL,
 seq.CURR_VAL,seq.STEP_VAL,seq.IS_CYCLE` + xuguTableCatalog + `
 JOIN ALL_COLUMNS c ON c.DB_ID=t.DB_ID AND c.TABLE_ID=t.TABLE_ID
 LEFT JOIN ALL_SEQUENCES seq ON seq.DB_ID=c.DB_ID AND seq.SEQ_ID=c.SERIAL_ID AND c.IS_SERIAL=TRUE` + xuguTableFilter + `
 AND t.TEMP_TYPE=0 AND t.ENA_TRANS=TRUE
 AND COALESCE(c.IS_HIDE,FALSE)=FALSE AND COALESCE(c.DELETED,FALSE)=FALSE ORDER BY c.COL_NO`

type xuguPhysicalColumn struct {
	source.ColumnInfo
	next, step  sql.NullInt64
	cycle       sql.NullBool
	replaceNull bool
}

func readXuguColumns(ctx context.Context, db repairAlterCatalog, schema, table string) ([]xuguPhysicalColumn, error) {
	rows, err := db.QueryContext(ctx, xuguColumnCatalog, schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []xuguPhysicalColumn
	for rows.Next() {
		var c xuguPhysicalColumn
		var scale sql.NullInt64
		var varying, notNull, identity, generated sql.NullBool
		var timestamp, def sql.NullString
		var onNull sql.NullInt64
		if err := rows.Scan(&c.Name, &c.DataType, &scale, &varying, &notNull, &identity, &generated, &timestamp, &def, &c.Ordinal, &onNull, &c.next, &c.step, &c.cycle); err != nil {
			return nil, err
		}
		c.Ordinal++
		c.DataType = strings.ToUpper(strings.TrimSpace(c.DataType))
		c.IsNullable = !notNull.Bool
		c.replaceNull = onNull.Int64 != 0
		if identity.Bool {
			c.Extra = "auto_increment"
		}
		if generated.Bool {
			c.Generated = "generated"
		}
		if def.Valid {
			c.Default = &def.String
		}
		switch c.DataType {
		case "CHAR", "VARCHAR", "BIT", "BINARY":
			c.Length = scale.Int64
			if c.DataType == "CHAR" && varying.Bool {
				c.DataType = "VARCHAR"
			}
		case "NUMERIC":
			if scale.Valid && scale.Int64 >= 0 {
				c.Precision = scale.Int64 >> 16
				c.Scale = scale.Int64 & 65535
			}
		case "DATETIME", "TIMESTAMP", "TIME":
			if strings.EqualFold(timestamp.String, "i") || strings.EqualFold(timestamp.String, "u") {
				c.DataType = "TIMESTAMP"
			}
			c.DateTimePrecision = scale.Int64
		case "INTERVAL YEAR":
			c.Precision = scale.Int64 >> 16
		}
		c.FormattedType = actualColumnType(c.ColumnInfo, "xugu")
		if c.DataType == "BIT" {
			c.FormattedType = fmt.Sprintf("BIT(%d)", c.Length)
		}
		if c.DataType == "TIMESTAMP" || c.DataType == "DATETIME" || c.DataType == "TIME" {
			c.FormattedType = fmt.Sprintf("%s(%d)", c.DataType, c.DateTimePrecision)
		}
		result = append(result, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("虚谷表 %s.%s 不存在、列不可见或不是支持事务的持久表", schema, table)
	}
	return result, nil
}

func (w *XuguWriter) checkXuguColumns(ctx context.Context, table string, cols map[string]xuguColumn) error {
	actual, err := readXuguColumns(ctx, w.db, w.schema, table)
	if err != nil {
		return err
	}
	if len(cols) != len(actual) {
		return fmt.Errorf("虚谷表 %s 列数 %d 与源表 %d 不符", table, len(actual), len(cols))
	}
	for _, dst := range actual {
		src, ok := cols[dst.Name]
		if !ok {
			return fmt.Errorf("虚谷表 %s 存在未匹配列 %s", table, dst.Name)
		}
		if err := xuguColumnCompatible(src, dst, ConstraintChecksDeferred(ctx)); err != nil {
			return fmt.Errorf("虚谷表 %s 列 %s: %w", table, dst.Name, err)
		}
	}
	return nil
}
func xuguColumnCompatible(src xuguColumn, dst xuguPhysicalColumn, deferConstraints bool) error {
	if dst.Generated != "" || dst.replaceNull || !deferConstraints && src.source.IsNullable && !dst.IsNullable {
		return fmt.Errorf("目标列可写性、NULL 或默认值替换属性不兼容")
	}
	identity := strings.Contains(strings.ToLower(src.source.Extra), "auto_increment")
	if identity != (dst.Extra == "auto_increment") {
		return fmt.Errorf("自增属性不一致")
	}
	if identity {
		next, err := strconv.ParseInt(src.source.XuguIdentityNext, 10, 64)
		if err != nil || !dst.step.Valid || dst.step.Int64 != 1 || !dst.cycle.Valid || dst.cycle.Bool || !dst.next.Valid || dst.next.Int64 < next {
			return fmt.Errorf("目标 IDENTITY 的续号或步长与源 AUTO_INCREMENT %s 不兼容", src.source.XuguIdentityNext)
		}
	}
	want, _, _ := strings.Cut(src.mapped, "(")
	if want == "INT" {
		want = "INTEGER"
	}
	got := dst.DataType
	if got == "INT" {
		got = "INTEGER"
	}
	valid := want == got
	if valid {
		switch want {
		case "CHAR", "VARCHAR", "BINARY", "BIT":
			var length int64
			_, err := fmt.Sscanf(src.mapped, want+"(%d)", &length)
			valid = err == nil && dst.Length >= length
			if want == "BIT" || want == "CHAR" {
				valid = valid && length == dst.Length
			}
		case "TIME", "TIMESTAMP", "DATETIME":
			valid = dst.DateTimePrecision >= src.source.DateTimePrecision
		case "NUMERIC":
			precision, scale, ok := typemap.XuguNumericPrecision(src.mapped)
			valid = ok && dst.Scale >= scale && dst.Precision-dst.Scale >= precision-scale
		case "INTERVAL YEAR":
			valid = dst.Precision >= 4
		}
	}
	if !valid {
		return fmt.Errorf("需要 %s，目标为 %s", src.mapped, dst.FormattedType)
	}
	return nil
}

func (w *XuguWriter) InspectMigrationDependencies(ctx context.Context) (MigrationDependencies, error) {
	const q = `SELECT cs.SCHEMA_NAME,c.TABLE_NAME,f.CONS_NAME,ps.SCHEMA_NAME,p.TABLE_NAME
 FROM ALL_CONSTRAINTS f JOIN ALL_TABLES c ON c.DB_ID=f.DB_ID AND c.TABLE_ID=f.TABLE_ID
 JOIN ALL_SCHEMAS cs ON cs.DB_ID=c.DB_ID AND cs.SCHEMA_ID=c.SCHEMA_ID
 JOIN ALL_TABLES p ON p.DB_ID=f.DB_ID AND p.TABLE_ID=f.REF_TABLE_ID
 JOIN ALL_SCHEMAS ps ON ps.DB_ID=p.DB_ID AND ps.SCHEMA_ID=p.SCHEMA_ID
 WHERE f.DB_ID=CURRENT_DB_ID AND f.CONS_TYPE='F' AND ps.SCHEMA_NAME=? ORDER BY cs.SCHEMA_NAME,c.TABLE_NAME,f.CONS_NAME`
	deps, err := readMigrationDependencies(ctx, w.db, w.schema, q, "SHOW CURRENT SCHEMA")
	if err != nil {
		return deps, err
	}
	var sensitive bool
	if err := w.db.QueryRowContext(ctx, "SHOW cata_case_sensitive").Scan(&sensitive); err != nil {
		return deps, err
	}
	deps.FoldNames = !sensitive
	return deps, nil
}
