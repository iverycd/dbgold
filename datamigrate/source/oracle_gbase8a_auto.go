package source

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

type oracle8aBinding struct {
	column, owner, sequence string
	object, kind            string
	reason                  string
}

// Read only this table's trigger bodies. A shared sequence is detected later
// via dependencies on the individual sequence, not by scanning all triggers.
func (r *OracleGBase8aReader) autoTriggers(ctx context.Context, table string) ([]oracle8aBinding, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT OWNER,TRIGGER_NAME,TRIGGER_TYPE,TRIGGERING_EVENT,WHEN_CLAUSE,TRIGGER_BODY
 FROM ALL_TRIGGERS WHERE TABLE_OWNER=:1 AND TABLE_NAME=:2 AND STATUS='ENABLED'
 AND TRIGGERING_EVENT LIKE '%INSERT%' ORDER BY OWNER,TRIGGER_NAME`, r.owner, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var bindings []oracle8aBinding
	for rows.Next() {
		var owner, trigger, kind, event string
		var when, body sql.NullString
		if err := rows.Scan(&owner, &trigger, &kind, &event, &when, &body); err != nil {
			return nil, err
		}
		text, err := oracleDMWithoutComments(body.String)
		if err == nil && !oracleSQLServerNextvalToken(text) {
			continue
		}
		binding, seqOwner, seq, err := parseOracleDMTrigger(body.String, when.String, owner, trigger)
		b := oracle8aBinding{column: binding.ColumnName, owner: seqOwner, sequence: seq, object: trigger, kind: "TRIGGER"}
		if err != nil {
			b.reason = fmt.Sprintf("触发器 %s 的序列赋值无法确认: %v", trigger, err)
		} else if owner != r.owner || kind != "BEFORE EACH ROW" || strings.TrimSpace(event) != "INSERT" {
			b.reason = fmt.Sprintf("触发器 %s 不是本用户的单一插入行级触发器", trigger)
		}
		bindings = append(bindings, b)
	}
	return bindings, rows.Err()
}

func (r *OracleGBase8aReader) discoverAuto(ctx context.Context, info *TableDDLInfo, meta *oracle8aMetadata) error {
	table := info.TableName
	bindings, err := r.autoTriggers(ctx, table)
	if err != nil {
		return fmt.Errorf("读取 Oracle 表 %s 的自增触发器: %w", table, err)
	}
	for i := range info.Columns {
		c := &info.Columns[i]
		b := oracle8aBinding{column: c.Name, owner: r.owner, kind: "TABLE", object: table}
		switch {
		case c.Identity != "":
			err := r.db.QueryRowContext(ctx, `SELECT SEQUENCE_NAME FROM ALL_TAB_IDENTITY_COLS
 WHERE OWNER=:1 AND TABLE_NAME=:2 AND COLUMN_NAME=:3`, r.owner, table, c.Name).Scan(&b.sequence)
			if err != nil {
				b.reason = fmt.Sprintf("无法确认标识列 %s 使用的序列: %v", c.Name, err)
			}
		case c.Default != nil && strings.Contains(c.Extra, "default_generated"):
			text, err := oracleDMWithoutComments(*c.Default)
			if err != nil || !oracleSQLServerNextvalToken(text) {
				continue
			}
			var direct bool
			b.owner, b.sequence, direct = oracleDMReference(text, r.owner)
			if !direct {
				b.reason = "默认值不是单一序列 NEXTVAL"
			}
			// A source default referencing a sequence must never become a
			// quoted string on a fallback column.
			c.Default = nil
		default:
			continue
		}
		bindings = append(bindings, b)
	}
	for _, b := range bindings {
		var col *ColumnInfo
		for i := range info.Columns {
			if info.Columns[i].Name == b.column {
				col = &info.Columns[i]
				break
			}
		}
		switch {
		case b.reason != "":
		case len(bindings) > 1:
			b.reason = "同一表检测到多个序列赋值，不能确定唯一自增列"
		case b.owner != r.owner:
			b.reason = "跨用户引用序列，无法确认是否共享"
		case col == nil:
			b.reason = "触发器引用的列未出现在表定义中"
		case !oracle8aExact(*col):
			b.reason = "自增列不是精确数值列"
		}
		if b.reason != "" {
			label := "表 " + table
			if b.column != "" {
				label += " 列 " + b.column
			}
			meta.warnings = append(meta.warnings, fmt.Sprintf("%s 未启用原生自增。%s。保留原值，后续写入需显式提供 ID", label, b.reason))
			continue
		}
		if col.Identity == "ALWAYS" {
			meta.warnings = append(meta.warnings, fmt.Sprintf("列 %s 的 GENERATED ALWAYS 限制在 GBase 8a 不生效", col.Name))
		}
		meta.auto = b
		col.Extra = strings.TrimSpace(col.Extra + " auto_increment")
	}
	return ctx.Err()
}

// Requiring one independent unique key avoids treating a composite key as
// an ID. A validated constraint may own a non-unique physical index.
func (r *OracleGBase8aReader) autoUnique(ctx context.Context, table, column string) error {
	const query = `SELECT COUNT(*) FROM (
 SELECT c.CONSTRAINT_NAME FROM ALL_CONSTRAINTS c JOIN ALL_CONS_COLUMNS k
 ON k.OWNER=c.OWNER AND k.CONSTRAINT_NAME=c.CONSTRAINT_NAME
 WHERE c.OWNER=:1 AND c.TABLE_NAME=:2 AND c.CONSTRAINT_TYPE IN ('P','U')
 AND c.STATUS='ENABLED' AND c.VALIDATED='VALIDATED'
 GROUP BY c.CONSTRAINT_NAME HAVING COUNT(*)=1 AND MAX(k.COLUMN_NAME)=:3
 UNION ALL
 SELECT i.INDEX_NAME FROM ALL_INDEXES i JOIN ALL_IND_COLUMNS k
 ON k.INDEX_OWNER=i.OWNER AND k.INDEX_NAME=i.INDEX_NAME
 WHERE i.TABLE_OWNER=:4 AND i.TABLE_NAME=:5 AND i.UNIQUENESS='UNIQUE'
 AND i.INDEX_TYPE='NORMAL' AND i.STATUS='VALID'
 GROUP BY i.OWNER,i.INDEX_NAME HAVING COUNT(*)=1 AND MAX(k.COLUMN_NAME)=:6)`
	var count int
	if err := r.db.QueryRowContext(ctx, query, r.owner, table, column, r.owner, table, column).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("列 %s 缺少独立且已验证的唯一键", column)
	}
	return nil
}

func (r *OracleGBase8aReader) autoSequence(ctx context.Context, b oracle8aBinding) (string, error) {
	// LAST_NUMBER is a cache high-water mark. Never call NEXTVAL to try to
	// resolve it. A cached sequence cannot establish the exact next value.
	var next, step, cycle, cache string
	err := r.db.QueryRowContext(ctx, `SELECT TO_CHAR(LAST_NUMBER,'TM9'),TO_CHAR(INCREMENT_BY,'TM9'),CYCLE_FLAG,TO_CHAR(CACHE_SIZE,'TM9')
 FROM ALL_SEQUENCES WHERE SEQUENCE_OWNER=:1 AND SEQUENCE_NAME=:2 AND LAST_NUMBER BETWEEN MIN_VALUE AND MAX_VALUE`, b.owner, b.sequence).Scan(&next, &step, &cycle, &cache)
	if err != nil {
		return "", fmt.Errorf("无法读取序列 %s: %w", b.sequence, err)
	}
	if step != "1" || cycle != "N" {
		return "", fmt.Errorf("序列 %s 必须为步长 1 的非循环递增序列", b.sequence)
	}
	if cache != "0" {
		return "", fmt.Errorf("序列 %s 已启用缓存，无法确认下一编号", b.sequence)
	}
	rows, err := r.db.QueryContext(ctx, `SELECT OWNER,NAME,TYPE FROM ALL_DEPENDENCIES
 WHERE REFERENCED_OWNER=:1 AND REFERENCED_NAME=:2 AND REFERENCED_TYPE='SEQUENCE'`, b.owner, b.sequence)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var owner, name, kind string
		if err := rows.Scan(&owner, &name, &kind); err != nil {
			return "", err
		}
		if owner != r.owner || name != b.object || kind != b.kind {
			return "", fmt.Errorf("序列 %s 由多个对象共享，不能按单表续号", b.sequence)
		}
		found = true
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("无法确认序列 %s 的专用依赖关系", b.sequence)
	}
	return next, nil
}

func (r *OracleGBase8aReader) GBase8aAutoValues(ctx context.Context, table, column, _ string) (string, string, string, error) {
	v, ok := r.plans.Load(table)
	if !ok || v.(oracle8aMetadata).auto.column != column {
		return "", "", "", fmt.Errorf("未确认自增列 %s.%s 的序列绑定", table, column)
	}
	if err := r.autoUnique(ctx, table, column); err != nil {
		return "", "", "", err
	}
	next, err := r.autoSequence(ctx, v.(oracle8aMetadata).auto)
	if err != nil {
		return "", "", "", err
	}
	id := quoteOracleIdentifier(column)
	var lo, hi sql.NullString
	q := "SELECT TO_CHAR(MIN(" + id + "),'TM9'),TO_CHAR(MAX(" + id + "),'TM9') FROM " + r.tableName(table)
	if err := r.db.QueryRowContext(ctx, q).Scan(&lo, &hi); err != nil {
		return "", "", "", err
	}
	return lo.String, hi.String, next, nil
}

func (r *OracleGBase8aReader) GBase8aAutoRow(ctx context.Context, table, id, high string, columns []ColumnInfo) ([]any, error) {
	exprs := make([]string, len(columns))
	values, dest := make([]any, len(columns)), make([]any, len(columns))
	for i, c := range columns {
		exprs[i] = oracle8aNumber(c.Name)
		dest[i] = &values[i]
	}
	q := "SELECT " + strings.Join(exprs, ",") + " FROM " + r.tableName(table) + " WHERE " + quoteOracleIdentifier(id) + "=TO_NUMBER(:1)"
	if err := r.db.QueryRowContext(ctx, q, high).Scan(dest...); err != nil {
		return nil, err
	}
	for i, v := range values {
		if v == nil {
			continue
		}
		text, err := gbase8aDecimalText(v)
		if err != nil {
			return nil, err
		}
		values[i] = text
	}
	return values, nil
}
