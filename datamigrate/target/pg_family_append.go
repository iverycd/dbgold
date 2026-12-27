package target

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/pgfamily"
	"dbgold/datamigrate/source"
	"github.com/lib/pq"
)

// PGAppendPermissionError identifies a verified load restriction. A failed
// catalog read is a separate preflight error, never a confirmed denial.
type PGAppendPermissionError struct {
	Table, Reason string
}

func (e *PGAppendPermissionError) Error() string {
	return fmt.Sprintf("目标表 %s %s", e.Table, e.Reason)
}

// info and the optional source constraints already use target identifiers.
// In include mode even NOT NULL checks are left to the target during COPY.
func CheckPGFamilyAppend(ctx context.Context, w Writer, table string, info *source.TableDDLInfo, expected ...*source.PGTable) error {
	if info == nil || len(info.Columns) == 0 {
		return fmt.Errorf("缺少表 %s 的源列定义", table)
	}
	t, err := pgFamilyInspector(ctx, w)
	if err != nil {
		return err
	}
	var insert, read, security bool
	q := `SELECT has_table_privilege(c.oid,'INSERT'), has_table_privilege(c.oid,'SELECT'), ` +
		t.optional("pg_class.relrowsecurity", "c.relrowsecurity", "FALSE") +
		` FROM @.pg_class c JOIN @.pg_namespace n ON n.oid=c.relnamespace
 WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind IN ('r','p')`
	if err := t.db.QueryRowContext(ctx, t.catalogSQL(q), t.schema, table).Scan(&insert, &read, &security); err != nil {
		return fmt.Errorf("读取目标表 %s 权限: %w", table, err)
	}
	switch {
	case !insert:
		return &PGAppendPermissionError{table, "缺少 PG 系追加预检要求的表级 INSERT 权限"}
	case !read:
		return &PGAppendPermissionError{table, "缺少读取追加基线所需的表级 SELECT 权限"}
	case security:
		return &PGAppendPermissionError{table, "已启用行级安全策略，PG 系追加预检不允许写入"}
	}
	if err := t.checkColumns(ctx, table, info); err != nil {
		return err
	}
	if err := CheckPGFamilyTriggers(ctx, w, table); err != nil {
		return err
	}
	if ConstraintChecksDeferred(ctx) {
		return nil
	}
	var src source.PGTable
	if len(expected) > 0 && expected[0] != nil {
		src = *expected[0]
	}
	if err := t.checkConstraints(ctx, table, &src); err != nil {
		return err
	}
	return t.checkUniqueIndexes(ctx, table, &src)
}

// PGFamilyRecoveryColumns freezes the target definition for a later recheck.
// It also rejects individual physical partitions and inherited tables.
func PGFamilyRecoveryColumns(ctx context.Context, w Writer, table string) ([]source.ColumnInfo, error) {
	kind, err := PGFamilyRelation(ctx, w, table)
	if err != nil {
		return nil, err
	}
	if kind != "r" && kind != "p" {
		return nil, fmt.Errorf("目标表 %s 不可补迁", table)
	}
	t, err := pgFamilyInspector(ctx, w)
	if err != nil {
		return nil, err
	}
	return t.columns(ctx, table)
}

func (t pgFamilyTarget) columns(ctx context.Context, table string) ([]source.ColumnInfo, error) {
	deferred := ConstraintChecksDeferred(ctx)
	nullability := "a.attnotnull"
	if deferred {
		nullability = "FALSE"
	}
	generated := t.optional("pg_attribute.attgenerated", "a.attgenerated", "''")
	identity := t.optional("pg_attribute.attidentity", "a.attidentity", "''")
	q := `SELECT a.attname,format_type(a.atttypid,a.atttypmod),tn.nspname,` + generated + "," + identity + "," + nullability + `,
 COALESCE(pg_get_expr(d.adbin,d.adrelid),'') FROM @.pg_class c
 JOIN @.pg_namespace n ON n.oid=c.relnamespace
 JOIN @.pg_attribute a ON a.attrelid=c.oid
 JOIN @.pg_type ty ON ty.oid=a.atttypid JOIN @.pg_namespace tn ON tn.oid=ty.typnamespace
 LEFT JOIN @.pg_attrdef d ON d.adrelid=c.oid AND d.adnum=a.attnum
 WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind IN ('r','p')
 AND a.attnum>0 AND NOT a.attisdropped ORDER BY a.attnum`
	rows, err := t.db.QueryContext(ctx, t.catalogSQL(q), t.schema, table)
	if err != nil {
		return nil, fmt.Errorf("读取目标表 %s 列定义: %w", table, err)
	}
	defer rows.Close()
	var columns []source.ColumnInfo
	for rows.Next() {
		var name, typ, namespace, gen, id, expr string
		var required bool
		if err := rows.Scan(&name, &typ, &namespace, &gen, &id, &required, &expr); err != nil {
			return nil, err
		}
		gen, id = strings.Trim(gen, "\x00"), strings.Trim(id, "\x00")
		col := source.ColumnInfo{Name: name, DataType: typ, FormattedType: typ, TypeSchema: namespace, Generated: gen, Identity: id, IsNullable: !required}
		if expr != "" {
			col.Default = &expr
		}
		columns = append(columns, col)
	}
	return columns, rows.Err()
}

func (t pgFamilyTarget) checkColumns(ctx context.Context, table string, info *source.TableDDLInfo) error {
	deferred := ConstraintChecksDeferred(ctx)
	columns, err := t.columns(ctx, table)
	if err != nil {
		return err
	}
	missing := make(map[string]source.ColumnInfo, len(info.Columns))
	for _, col := range info.Columns {
		if _, ok := missing[col.Name]; ok {
			return fmt.Errorf("表 %s 列映射重名 %s", table, col.Name)
		}
		missing[col.Name] = col
	}
	for _, col := range columns {
		name, typ, namespace, gen, id, required := col.Name, col.FormattedType, col.TypeSchema, col.Generated, col.Identity, !col.IsNullable
		expr := ""
		if col.Default != nil {
			expr = *col.Default
		}
		c, ok := missing[name]
		if !ok {
			if !deferred && required && expr == "" && id == "" && gen == "" {
				return fmt.Errorf("目标表 %s 额外列 %s 为 NOT NULL 且没有默认值", table, name)
			}
			continue
		}
		delete(missing, name)
		if c.Generated != gen || gen != "" && (c.Default == nil || !pgfamily.EqualSQL(*c.Default, expr)) {
			return fmt.Errorf("目标表 %s 列 %s 生成列定义与源列不兼容", table, name)
		}
		if !deferred && required && c.IsNullable {
			return fmt.Errorf("目标表 %s 列 %s 存在额外 NOT NULL 约束", table, name)
		}
		if !pgFamilyColumnFits(c, namespace, typ) {
			return fmt.Errorf("目标表 %s 列 %s 类型 %s 不兼容源类型 %s", table, name, typ, c.FormattedType)
		}
	}
	for _, c := range info.Columns {
		if _, absent := missing[c.Name]; absent {
			return fmt.Errorf("目标表 %s 不存在或缺少列 %s", table, c.Name)
		}
	}
	return nil
}

func pgFamilyColumnFits(c source.ColumnInfo, namespace, typ string) bool {
	builtin := func(s string) bool { return s == "pg_catalog" || s == "sys_catalog" }
	if c.TypeSchema != "" && !(builtin(c.TypeSchema) && builtin(namespace)) && c.TypeSchema != namespace {
		return false
	}
	want := c.FormattedType
	if want == "" {
		want = c.DataType
	}
	src, dst := canonicalRepairColumnType("postgres", "", want), canonicalRepairColumnType("postgres", "", typ)
	if src == dst {
		return true
	}
	if !builtin(namespace) {
		return false
	}
	switch src {
	case "smallint":
		return dst == "int" || dst == "bigint"
	case "int":
		return dst == "bigint"
	case "real":
		return dst == "double precision"
	}
	if src == "text" || src == "varchar" || strings.HasPrefix(src, "varchar(") && !strings.Contains(src, "[") {
		if dst == "text" || dst == "varchar" {
			return true
		}
		var length int64
		if _, err := fmt.Sscanf(dst, "varchar(%d)", &length); err == nil && fmt.Sprintf("varchar(%d)", length) == dst {
			return c.Length > 0 && c.Length <= length
		}
	}
	if strings.HasPrefix(src, "decimal(") && !strings.Contains(src, "[") {
		if dst == "decimal" {
			return true
		}
		var precision, scale int64
		if _, err := fmt.Sscanf(dst, "decimal(%d,%d)", &precision, &scale); err == nil && fmt.Sprintf("decimal(%d,%d)", precision, scale) == dst {
			return c.Precision > 0 && scale >= c.Scale && precision-scale >= c.Precision-c.Scale
		}
	}
	return false
}

func (t pgFamilyTarget) checkConstraints(ctx context.Context, table string, src *source.PGTable) error {
	q := pgFamilyScope + `SELECT k.conname,k.contype,pg_get_constraintdef(k.oid),COALESCE(n.nspname,''),COALESCE(r.relname,''),
 k.confmatchtype,k.confdeltype,k.confupdtype,
 ARRAY(SELECT a.attname::text FROM generate_subscripts(k.conkey,1) i JOIN @.pg_attribute a ON a.attrelid=k.conrelid AND a.attnum=k.conkey[i] ORDER BY i)::text,
 ARRAY(SELECT a.attname::text FROM generate_subscripts(k.confkey,1) i JOIN @.pg_attribute a ON a.attrelid=k.confrelid AND a.attnum=k.confkey[i] ORDER BY i)::text
 FROM scope t JOIN @.pg_constraint k ON k.conrelid=t.oid LEFT JOIN @.pg_class r ON r.oid=k.confrelid
 LEFT JOIN @.pg_namespace n ON n.oid=r.relnamespace WHERE k.contype IN ('c','x','f') ORDER BY k.conname`
	rows, err := t.db.QueryContext(ctx, t.catalogSQL(q), t.schema, table)
	if err != nil {
		return fmt.Errorf("读取目标表 %s 的约束: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, kind, def, schema, parent, match, del, upd string
		var cols, refs pq.StringArray
		if err := rows.Scan(&name, &kind, &def, &schema, &parent, &match, &del, &upd, &cols, &refs); err != nil {
			return err
		}
		if kind != "f" && slices.ContainsFunc(src.Checks, func(o source.PGObject) bool {
			return pgfamily.EqualSQL(o.Definition, def)
		}) {
			continue
		}
		if kind == "f" && schema == t.schema && slices.ContainsFunc(src.ForeignKeys, func(fk source.FKInfo) bool {
			action := map[string]string{"a": "NO ACTION", "r": "RESTRICT", "n": "SET NULL", "d": "SET DEFAULT", "c": "CASCADE"}
			return fk.RefTable == parent && slices.Equal(cols, fk.Columns) && slices.Equal(refs, fk.RefColumns) &&
				fk.OnDelete == action[del] && fk.OnUpdate == action[upd] &&
				(fk.PG != nil && fk.PG.Match == match || fk.PG == nil && match == "s")
		}) {
			continue
		}
		return fmt.Errorf("目标表 %s 已有约束 %s 与源定义不兼容: %s", table, name, def)
	}
	return rows.Err()
}

func (t pgFamilyTarget) checkUniqueIndexes(ctx context.Context, table string, src *source.PGTable) error {
	count := t.optional("pg_index.indnkeyatts", "i.indnkeyatts", "i.indnatts")
	nulls := t.optional("pg_index.indnullsnotdistinct", "i.indnullsnotdistinct", "FALSE")
	q := pgFamilyScope + `SELECT c.relname,i.indisprimary,` + nulls + `,pg_get_indexdef(i.indexrelid),
 ARRAY(SELECT a.attname::text FROM generate_series(0,` + count + `-1) j
 JOIN @.pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=i.indkey[j] ORDER BY j)::text,
 i.indexprs IS NOT NULL OR i.indpred IS NOT NULL OR EXISTS (
 SELECT 1 FROM @.pg_opclass o WHERE o.oid=ANY(i.indclass) AND NOT o.opcdefault)
 FROM scope t JOIN @.pg_index i ON i.indrelid=t.oid JOIN @.pg_class c ON c.oid=i.indexrelid
 WHERE i.indisunique ORDER BY c.relname`
	rows, err := t.db.QueryContext(ctx, t.catalogSQL(q), t.schema, table)
	if err != nil {
		return fmt.Errorf("读取目标表 %s 的主键或唯一索引: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, def string
		var primary, nulls, complex bool
		var cols pq.StringArray
		if err := rows.Scan(&name, &primary, &nulls, &def, &cols, &complex); err != nil {
			return err
		}
		if !slices.ContainsFunc(src.Indexes, func(idx source.IndexInfo) bool {
			if !idx.IsUnique && !idx.IsPrimary || idx.IsPrimary != primary {
				return false
			}
			p := idx.PG
			if complex || p != nil && (p.Expressions != "" || p.Predicate != "" || p.NonDefaultCollation || p.NonDefaultOpClass) {
				return pgfamily.EqualSQL(idx.Definition, def)
			}
			keys := idx.Columns
			if p != nil && p.KeyCount > 0 && p.KeyCount < len(keys) {
				keys = keys[:p.KeyCount]
			}
			return len(cols) != 0 && slices.Equal(cols, keys) && (!nulls || p != nil && p.NullsNotDistinct)
		}) {
			return fmt.Errorf("目标表 %s 已有主键或唯一索引 %s 与源定义不兼容: %s", table, name, def)
		}
	}
	return rows.Err()
}
