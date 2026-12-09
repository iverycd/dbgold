package target

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"dbgold/datamigrate/damengnative"
	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/internal/jdbcbridge"
)

type repairAlterCatalog interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type repairAlterColumn struct {
	Info                     source.ColumnInfo
	Collation                string
	HasCollation             bool
	Attributes               string
	AttributesWithoutCharset string
	Declaration              string
	Charset                  string
	OtherAttributes          string
}

type repairAlterLayout struct {
	Exists            bool
	Family            string
	Identity          string
	PhysicalIdentity  string
	Description       string
	TableAttributes   string
	IndexPrefixes     map[string]int
	ProtectedColumns  map[string]string
	Columns           []repairAlterColumn
	mysqlPartitioned  bool // Derived from Description and excluded from the saved fingerprint.
	mysqlIdentityMode string
}

type repairAlterReadMode uint8

const (
	repairAlterReadColumns repairAlterReadMode = iota
	repairAlterReadPreview
	repairAlterReadFingerprint
	repairAlterReadVerification
)

// InspectRepairTableTypeTarget describes the actual target table, including
// columns that have no original source-column mapping.
func InspectRepairTableTypeTarget(ctx context.Context, w Writer, o repair.Object) (repair.TableAlterTarget, error) {
	layout, err := inspectRepairAlterLayout(ctx, w, o, repairAlterReadColumns)
	if err != nil {
		return repair.TableAlterTarget{}, err
	}
	sourceByTarget := make(map[string]string, len(o.ColumnMapping))
	for sourceCol, targetCol := range o.ColumnMapping {
		sourceByTarget[targetCol] = sourceCol
	}
	sourceTypes := make(map[string]string, len(o.SourceColumns))
	for _, c := range o.SourceColumns {
		typ := c.FormattedType
		if typ == "" {
			typ = source.FormatColumnType(c)
		}
		sourceTypes[c.Name] = typ
	}
	result := repair.TableAlterTarget{Exists: layout.Exists, Columns: []repair.TableTypeColumn{}}
	for _, c := range layout.Columns {
		name := c.Info.Name
		sourceName := sourceByTarget[name]
		if sourceName == "" && sourceTypes[name] != "" {
			sourceName = name
		}
		result.Columns = append(result.Columns, repair.TableTypeColumn{
			SourceName: sourceName, SourceType: sourceTypes[sourceName], TargetName: name, TargetType: c.Declaration,
		})
	}
	return result, nil
}

// PlanRepairTableAlter freezes the existing catalog and one set of exact,
// schema-qualified ALTER units without writing to the table.
func PlanRepairTableAlter(ctx context.Context, w Writer, o repair.Object, types map[string]string) (*repair.TableAlterPlan, []repair.Unit, error) {
	layout, err := inspectRepairAlterLayout(ctx, w, o, repairAlterReadPreview)
	if err != nil {
		return nil, nil, err
	}
	return buildRepairTableAlter(w.Dialect(), o, layout, types)
}

func inspectRepairAlterLayout(ctx context.Context, w Writer, o repair.Object, mode repairAlterReadMode) (repairAlterLayout, error) {
	a, err := repairAlterAccess(ctx, w, o)
	if err != nil {
		return repairAlterLayout{}, err
	}
	if a.family != "mysql" && a.family != "postgres" {
		return readRepairAlterLayout(ctx, w, o, a.family, a.db, mode)
	}
	conn, closeSession, err := disposableRepairConnection(ctx, a.db)
	if err != nil {
		return repairAlterLayout{}, err
	}
	defer closeSession()
	if a.family == "mysql" {
		if err = mysqlRepairAlterSetLockTimeout(ctx, conn); err == nil && mode != repairAlterReadColumns {
			err = mysqlRepairAlterReadSQLMode(ctx, conn)
		}
		if err == nil && mode == repairAlterReadPreview {
			err = mysqlRepairAlterLiveTableStats(ctx, conn)
		}
	} else {
		_, err = conn.ExecContext(ctx, repairSchemaSQL(a.family, w, o.Schema))
	}
	if err != nil {
		return repairAlterLayout{}, err
	}
	return readRepairAlterLayout(ctx, w, o, a.family, conn, mode)
}

func repairAlterAccess(ctx context.Context, w Writer, o repair.Object) (repairTarget, error) {
	a, err := repairAccess(w)
	if err != nil {
		return a, err
	}
	schema, err := ResolveRepairSchema(ctx, w)
	if err != nil {
		return a, err
	}
	if schema == "" || schema != o.Schema || o.TargetName == "" || strings.ContainsRune(o.TargetName, 0) {
		return a, fmt.Errorf("目标 Schema 或表名与原修复对象不一致")
	}
	return a, nil
}

func readRepairAlterLayout(ctx context.Context, w Writer, o repair.Object, family string, q repairAlterCatalog, mode repairAlterReadMode) (repairAlterLayout, error) {
	if family == "oscar" {
		return readOscarRepairAlterLayout(ctx, w.(*OscarWriter), o)
	}
	layout := repairAlterLayout{Family: family}
	if family == "mysql" {
		if mode == repairAlterReadColumns {
			return readMySQLRepairAlterColumns(ctx, q, o)
		}
		return readMySQLRepairAlterLayout(ctx, q, w.(*MySQLWriter).db, o, mode)
	}

	var identityQuery, columnQuery string
	switch family {
	case "postgres":
		identityQuery = `SELECT c.oid::text FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind IN ('r','p')`
		columnQuery = `SELECT a.attname,pg_catalog.format_type(a.atttypid,a.atttypmod),a.attnotnull,
COALESCE(pg_catalog.pg_get_expr(d.adbin,d.adrelid),''),COALESCE(row_to_json(a)->>'attidentity',''),
COALESCE(row_to_json(a)->>'attgenerated',''),a.attnum,cn.nspname,co.collname,pg_catalog.col_description(a.attrelid,a.attnum)
FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_class c ON c.oid=a.attrelid
JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum
LEFT JOIN pg_catalog.pg_collation co ON co.oid=a.attcollation
LEFT JOIN pg_catalog.pg_namespace cn ON cn.oid=co.collnamespace
WHERE n.nspname=$1 AND c.relname=$2 AND a.attnum>0 AND NOT a.attisdropped ORDER BY a.attnum`
	case "sqlserver":
		identityQuery = `SELECT CONVERT(varchar(20), t.object_id) FROM sys.tables t JOIN sys.schemas s ON s.schema_id=t.schema_id WHERE s.name=@p1 AND t.name=@p2 AND t.is_ms_shipped=0`
		columnQuery = `SELECT c.name,t.name,CASE WHEN t.name IN ('nvarchar','nchar') AND c.max_length>0 THEN c.max_length/2 ELSE c.max_length END,
c.precision,c.scale,c.is_nullable,OBJECT_DEFINITION(c.default_object_id),
c.is_identity,c.is_computed,c.column_id,COALESCE(c.collation_name,''),ts.name,t.is_user_defined,CONVERT(nvarchar(max),ep.value),
c.is_sparse,c.is_filestream,c.is_rowguidcol,c.is_ansi_padded,c.is_column_set
FROM sys.columns c JOIN sys.types t ON c.user_type_id=t.user_type_id JOIN sys.schemas ts ON ts.schema_id=t.schema_id
JOIN sys.tables tb ON tb.object_id=c.object_id JOIN sys.schemas s ON s.schema_id=tb.schema_id
LEFT JOIN sys.extended_properties ep ON ep.class=1 AND ep.major_id=c.object_id AND ep.minor_id=c.column_id AND ep.name=N'MS_Description'
WHERE s.name=@p1 AND tb.name=@p2 ORDER BY c.column_id`
	case "oracle", "dameng":
		a, b := ":1", ":2"
		if family == "dameng" {
			a, b = "?", "?"
		}
		identityQuery = `SELECT CAST(OBJECT_ID AS VARCHAR(30)) FROM ALL_OBJECTS WHERE OWNER=` + a + ` AND OBJECT_NAME=` + b + ` AND OBJECT_TYPE='TABLE'`
		columnQuery = `SELECT c.COLUMN_NAME,c.DATA_TYPE,c.DATA_TYPE_OWNER,c.CHAR_USED,COALESCE(c.CHAR_LENGTH,0),
COALESCE(c.DATA_LENGTH,0),COALESCE(c.DATA_PRECISION,0),COALESCE(c.DATA_SCALE,0),c.NULLABLE,c.DATA_DEFAULT,c.COLUMN_ID,cm.COMMENTS
FROM ALL_TAB_COLUMNS c LEFT JOIN ALL_COL_COMMENTS cm ON cm.OWNER=c.OWNER AND cm.TABLE_NAME=c.TABLE_NAME AND cm.COLUMN_NAME=c.COLUMN_NAME
WHERE c.OWNER=` + a + ` AND c.TABLE_NAME=` + b + ` ORDER BY c.COLUMN_ID`
	case "xugu":
		identityQuery = `SELECT CAST(t.TABLE_ID AS VARCHAR(40))` + xuguTableCatalog + xuguTableFilter + ` AND t.TEMP_TYPE=0 AND t.ENA_TRANS=TRUE`
	default:
		return layout, fmt.Errorf("目标 %s 暂无列类型修复适配", w.DBType())
	}
	if err := q.QueryRowContext(ctx, identityQuery, o.Schema, o.TargetName).Scan(&layout.Identity); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return layout, nil
		}
		return layout, err
	}
	layout.Exists = true
	if family == "xugu" {
		columns, err := readXuguColumns(ctx, q, o.Schema, o.TargetName)
		if err != nil {
			return layout, err
		}
		layout.ProtectedColumns = make(map[string]string)
		for _, c := range columns {
			layout.Columns = append(layout.Columns, repairAlterColumn{Info: c.ColumnInfo, Declaration: c.FormattedType})
			if c.replaceNull || c.Extra != "" || c.Generated != "" {
				layout.ProtectedColumns[c.Name] = "列包含自增、生成表达式或特殊默认值"
			}
		}
		if mode != repairAlterReadColumns {
			err = readXuguRepairAlterDependencies(ctx, q, o, &layout)
		}
		return layout, err
	}
	rows, err := q.QueryContext(ctx, columnQuery, o.Schema, o.TargetName)
	if err != nil {
		return layout, err
	}
	defer rows.Close()
	for rows.Next() {
		var c repairAlterColumn
		var def, comment sql.NullString
		switch family {
		case "postgres":
			var notNull bool
			var collationSchema, collationName sql.NullString
			if err = rows.Scan(&c.Info.Name, &c.Declaration, &notNull, &def, &c.Info.Identity, &c.Info.Generated, &c.Info.Ordinal, &collationSchema, &collationName, &comment); err != nil {
				return layout, err
			}
			c.Info.IsNullable = !notNull
			c.HasCollation = collationSchema.Valid && collationName.Valid
			if c.HasCollation && !(collationSchema.String == "pg_catalog" && collationName.String == "default") {
				c.Collation = w.Dialect().QualifyTable(collationSchema.String, collationName.String)
			}
		case "sqlserver":
			var identity, generated, userType bool
			var sparse, filestream, rowGuid, padding, columnSet bool
			var owner string
			if err = rows.Scan(&c.Info.Name, &c.Info.DataType, &c.Info.Length, &c.Info.Precision, &c.Info.Scale,
				&c.Info.IsNullable, &def, &identity, &generated, &c.Info.Ordinal, &c.Collation, &owner, &userType, &comment,
				&sparse, &filestream, &rowGuid, &padding, &columnSet); err != nil {
				return layout, err
			}
			if sparse || filestream || rowGuid || columnSet || !padding && (isRepairAlterCharacterType(c.Info.DataType) || c.Info.DataType == "binary" || c.Info.DataType == "varbinary") {
				if layout.ProtectedColumns == nil {
					layout.ProtectedColumns = make(map[string]string)
				}
				layout.ProtectedColumns[c.Info.Name] = "列包含 SQL Server 特有的存储或填充选项"
			}
			c.HasCollation = c.Collation != ""
			c.Info.DateTimePrecision = c.Info.Scale
			if identity {
				c.Info.Identity = "identity"
			}
			if generated {
				c.Info.Generated = "generated"
			}
			c.Declaration = actualColumnType(c.Info, family)
			if userType {
				c.Declaration = w.Dialect().QualifyTable(owner, c.Info.DataType)
			}
		case "oracle", "dameng":
			var owner, charUsed sql.NullString
			var nullable string
			if err = rows.Scan(&c.Info.Name, &c.Info.DataType, &owner, &charUsed, &c.Info.Length, &c.Info.DataLength,
				&c.Info.Precision, &c.Info.Scale, &nullable, &def, &c.Info.Ordinal, &comment); err != nil {
				return layout, err
			}
			c.Info.IsNullable = nullable == "Y"
			c.Info.CharUsed = charUsed.String
			if c.Info.DataType == "RAW" {
				c.Info.Length = c.Info.DataLength
			}
			c.Declaration = source.FormatColumnType(c.Info)
			if owner.Valid && owner.String != "" {
				c.Declaration = w.Dialect().QualifyTable(owner.String, c.Info.DataType)
			} else if c.Info.DataType == "FLOAT" && c.Info.Precision > 0 {
				c.Declaration = fmt.Sprintf("FLOAT(%d)", c.Info.Precision)
			}
		}
		if def.Valid {
			c.Info.Default = &def.String
		}
		c.Info.Comment = comment.String
		layout.Columns = append(layout.Columns, c)
	}
	if err = rows.Err(); err != nil {
		return layout, err
	}
	return layout, nil
}

func readOscarRepairAlterLayout(ctx context.Context, w *OscarWriter, o repair.Object) (repairAlterLayout, error) {
	layout := repairAlterLayout{Family: "oscar"}
	owner, err := oscarPartitionLiteral(o.Schema)
	if err != nil {
		return layout, err
	}
	name, err := oscarPartitionLiteral(o.TargetName)
	if err != nil {
		return layout, err
	}
	id, err := w.bridge.QueryInt64(ctx, w.session, `SELECT COALESCE(MAX(CAST(c.OID AS BIGINT)),0) FROM SYS_CLASS c JOIN SYS_NAMESPACE n ON n.OID=c.RELNAMESPACE WHERE n.NSPNAME=`+owner+` AND c.RELNAME=`+name+` AND c.RELKIND IN ('r','p')`)
	if err != nil || id == 0 {
		return layout, err
	}
	layout.Exists, layout.Identity = true, fmt.Sprint(id)
	reader, ok := w.bridge.(interface {
		MigrationColumns(context.Context, uint64, string, string) ([]jdbcbridge.MigrationColumn, error)
	})
	if !ok {
		return layout, fmt.Errorf("神通连接缺少可核验的列目录")
	}
	metadata, err := reader.MigrationColumns(ctx, w.session, o.Schema, o.TargetName)
	if err != nil {
		return layout, err
	}
	for _, m := range metadata {
		c := source.ColumnInfo{Name: m.Name, DataType: m.Type, Length: m.Size, DataLength: m.OctetLength, Precision: m.Size, Scale: m.Scale,
			DateTimePrecision: m.Scale, Ordinal: int(m.Ordinal), IsNullable: m.Nullable, Default: m.Default, Comment: m.Comment}
		if strings.EqualFold(m.AutoIncrement, "YES") {
			c.Identity = "identity"
		}
		if strings.EqualFold(m.Generated, "YES") {
			c.Generated = "generated"
		}
		layout.Columns = append(layout.Columns, repairAlterColumn{Info: c, Declaration: source.FormatColumnType(c)})
	}
	return layout, nil
}

var repairAlterCollation = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

func buildRepairTableAlter(d dialect.Dialect, o repair.Object, layout repairAlterLayout, types map[string]string) (*repair.TableAlterPlan, []repair.Unit, error) {
	if !layout.Exists || len(layout.Columns) == 0 {
		return nil, nil, fmt.Errorf("目标表不存在或没有可读取的列")
	}
	plan := &repair.TableAlterPlan{
		ColumnTypes: make(map[string]string, len(types)), TargetFingerprint: repair.Hash(layout), IdentityMode: layout.mysqlIdentityMode,
	}
	quote := d.QuoteIdent
	if layout.Family == "dameng" {
		quote = damengnative.Quote
	}
	qualified := quote(o.Schema) + "." + quote(o.TargetName)
	columns := make(map[string]bool, len(layout.Columns))
	var clauses []string
	for _, c := range layout.Columns {
		name := c.Info.Name
		columns[name] = true
		raw := strings.TrimSpace(types[name])
		if raw == "" {
			continue
		}
		typ, err := dialect.NormalizeRepairColumnType(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("目标列 %s: %w", name, err)
		}
		if canonicalRepairColumnType(layout.Family, o.Schema, typ) == canonicalRepairColumnType(layout.Family, o.Schema, c.Declaration) {
			continue
		}
		if reason := layout.ProtectedColumns[name]; reason != "" {
			return nil, nil, fmt.Errorf("目标列 %s 无法保持原有属性: %s", name, reason)
		}
		quoted := quote(name)
		var clause string
		switch layout.Family {
		case "mysql":
			if prefix := layout.IndexPrefixes[name]; prefix != 0 {
				parts := mysqlRepairAlterStringLength.FindStringSubmatch(canonicalRepairColumnType("mysql", o.Schema, typ))
				if len(parts) != 0 {
					length, err := strconv.Atoi(parts[1])
					if err == nil && length < prefix {
						return nil, nil, fmt.Errorf("目标列 %s 的新长度会缩短现有索引前缀 %d", name, prefix)
					}
				}
			}
			clause = "MODIFY COLUMN " + quoted + " " + typ + mysqlRepairAlterAttributes(c, typ)
		case "postgres":
			clause = "ALTER COLUMN " + quoted + " TYPE " + typ
			if c.Collation != "" && isRepairAlterCharacterType(typ) {
				clause += " COLLATE " + c.Collation
			}
			clause += " USING CAST(" + quoted + " AS " + typ + ")"
		case "sqlserver":
			clause = "ALTER COLUMN " + quoted + " " + typ
			if isRepairAlterCharacterType(typ) && c.Collation != "" {
				if !repairAlterCollation.MatchString(c.Collation) {
					return nil, nil, fmt.Errorf("无法保留目标列 %s 的排序规则", name)
				}
				clause += " COLLATE " + c.Collation
			}
			if c.Info.IsNullable {
				clause += " NULL"
			} else {
				clause += " NOT NULL"
			}
		case "oracle":
			clause = quoted + " " + typ
		case "dameng":
			clause = "MODIFY " + quoted + " " + typ
		case "oscar":
			clause = "MODIFY " + quoted + " " + typ
		case "xugu":
			clause = "ALTER COLUMN " + quoted + " " + typ
			if !c.Info.IsNullable {
				clause += " NOT NULL"
			}
			if c.Info.Default != nil {
				clauseDefault, err := xuguRepairAlterDefault(*c.Info.Default)
				if err != nil {
					return nil, nil, fmt.Errorf("无法保留虚谷目标列 %s 的默认值: %w", name, err)
				}
				clause += " DEFAULT " + clauseDefault
			}
		default:
			return nil, nil, fmt.Errorf("目标 %s 暂无列类型修复适配", layout.Family)
		}
		clauses = append(clauses, clause)
		plan.ColumnTypes[name] = typ
	}
	for col := range types {
		if !columns[col] {
			return nil, nil, fmt.Errorf("目标表不存在列 %s", col)
		}
	}
	if len(clauses) == 0 {
		return nil, nil, fmt.Errorf("请更改至少一个目标列类型")
	}
	prefix := "ALTER TABLE " + qualified + " "
	statements := make([]string, 0, len(clauses))
	switch layout.Family {
	case "mysql", "postgres":
		statements = append(statements, prefix+strings.Join(clauses, ",\n  "))
	case "oracle":
		statements = append(statements, prefix+"MODIFY ("+strings.Join(clauses, ",\n  ")+")")
	default:
		for _, clause := range clauses {
			statements = append(statements, prefix+clause)
		}
	}
	units := make([]repair.Unit, len(statements))
	for i, s := range statements {
		units[i] = repair.Unit{ID: fmt.Sprintf("alter-column-%d", i+1), SQL: s, OriginalSQL: s, Status: "pending", Selected: true}
	}
	return plan, units, nil
}

func isRepairAlterCharacterType(typ string) bool {
	base, _, _ := strings.Cut(strings.ToUpper(typ), "(")
	switch strings.TrimSpace(base) {
	case "CHAR", "CHARACTER", "VARCHAR", "CHARACTER VARYING", "NCHAR", "NVARCHAR", "TEXT", "NTEXT",
		"TINYTEXT", "MEDIUMTEXT", "LONGTEXT", "ENUM", "SET", "CITEXT", "NAME", "BPCHAR":
		return true
	default:
		return false
	}
}

// ExecuteRepairTableAlter independently regenerates the saved SQL before the
// first target write. MySQL/table locks and transactional relation locks hold
// the checked schema steady until the database takes its own ALTER locks.
func ExecuteRepairTableAlter(ctx context.Context, w Writer, o repair.Object, units []repair.Unit, onStep func([]repair.Unit) error) ([]repair.Unit, error) {
	out := slices.Clone(units)
	if o.TableAlterPlan == nil || o.TableAlterPlan.TargetFingerprint == "" {
		return out, fmt.Errorf("缺少已核对的目标列类型修改方案")
	}
	a, err := repairAlterAccess(ctx, w, o)
	if err != nil {
		return out, err
	}
	selected, err := selectedRepairSteps(out)
	if err != nil {
		return out, err
	}
	if len(selected) != len(out) {
		return out, fmt.Errorf("请执行完整的列类型修改方案")
	}
	qualified := w.Dialect().QualifyTable(o.Schema, o.TargetName)
	var conn *sql.Conn
	var q repairAlterCatalog = a.db
	var executor sqlExecutor
	var tx *sql.Tx
	var mysqlMode string
	switch a.family {
	case "oscar":
		// A JDBC writer already owns a dedicated session.
	case "sqlserver":
		owned, closeSession, err := w.(*SQLServerWriter).session(ctx)
		if err != nil {
			return out, err
		}
		defer closeSession()
		conn = owned
	default:
		owned, closeSession, err := disposableRepairConnection(ctx, a.db)
		if err != nil {
			return out, err
		}
		defer closeSession()
		conn = owned
	}
	if conn != nil {
		q, executor = conn, conn
	}
	if a.family == "postgres" {
		if _, err = conn.ExecContext(ctx, repairSchemaSQL(a.family, w, o.Schema)); err != nil {
			return out, err
		}
	}
	if a.family == "sqlserver" {
		if _, err = conn.ExecContext(ctx, "SET LOCK_TIMEOUT 5000"); err != nil {
			return out, err
		}
	}
	switch a.family {
	case "mysql":
		if err = conn.QueryRowContext(ctx, "SELECT @@SESSION.sql_mode").Scan(&mysqlMode); err != nil {
			return out, err
		}
		if err = mysqlRepairAlterReadSQLMode(ctx, conn); err != nil {
			return out, err
		}
		if err = mysqlRepairAlterSetLockTimeout(ctx, conn); err != nil {
			return out, err
		}
		if o.TableAlterPlan.IdentityMode != "" {
			if err = mysqlRepairAlterLiveTableStats(ctx, conn); err != nil {
				return out, err
			}
		}
		if _, err = conn.ExecContext(ctx, "LOCK TABLES "+qualified+" WRITE"); err != nil {
			return out, fmt.Errorf("取得目标表写锁失败，请重新核对目标表: %w", err)
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			_, _ = conn.ExecContext(cleanup, "UNLOCK TABLES")
		}()
	case "postgres", "sqlserver":
		tx, err = conn.BeginTx(ctx, nil)
		if err != nil {
			return out, err
		}
		defer tx.Rollback()
		q, executor = tx, tx
		if a.family == "postgres" {
			if _, err = tx.ExecContext(ctx, "LOCK TABLE "+qualified+" IN ACCESS EXCLUSIVE MODE NOWAIT"); err != nil {
				return out, fmt.Errorf("取得目标表写锁失败，请重新核对目标表: %w", err)
			}
		} else {
			var unused int
			err = tx.QueryRowContext(ctx, "SELECT TOP (1) 1 FROM "+qualified+" WITH (TABLOCKX,HOLDLOCK)").Scan(&unused)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return out, fmt.Errorf("取得目标表写锁失败，请重新核对目标表: %w", err)
			}
		}
	}
	before, err := readRepairAlterLayout(ctx, w, o, a.family, q, repairAlterReadFingerprint)
	if err != nil {
		return out, err
	}
	if repair.Hash(before) != o.TableAlterPlan.TargetFingerprint {
		return out, fmt.Errorf("目标表定义发生变化，请重新生成并核对 ALTER SQL")
	}
	_, expected, err := buildRepairTableAlter(w.Dialect(), o, before, o.TableAlterPlan.ColumnTypes)
	if err != nil {
		return out, err
	}
	if !slices.EqualFunc(out, expected, func(a, b repair.Unit) bool {
		return a.ID == b.ID && a.SQL == b.SQL && a.OriginalSQL == b.OriginalSQL && !a.Destructive
	}) {
		return out, fmt.Errorf("已保存的 ALTER SQL 与目标列修改方案不一致")
	}
	if a.family == "mysql" {
		if _, err = conn.ExecContext(ctx, "SET SESSION sql_mode=CONCAT_WS(',', NULLIF(?,''), 'NO_BACKSLASH_ESCAPES'), foreign_key_checks=1", mysqlMode); err != nil {
			return out, err
		}
	}
	execute := func(i int) error {
		if oscar, ok := w.(*OscarWriter); ok {
			return execOscarObserved(ctx, oscar, out[i].SQL)
		}
		if _, err := executeTargetSQL(ctx, executor, out[i].SQL); err != nil {
			return err
		}
		if tx == nil || i != selected[len(selected)-1] {
			return nil
		}
		after, err := readRepairAlterLayout(ctx, w, o, a.family, q, repairAlterReadVerification)
		if err == nil {
			err = verifyRepairTableAlter(o, before, after)
		}
		if err != nil {
			return fmt.Errorf("提交前核对目标表失败: %w", err)
		}
		return nil
	}
	if err = runRepairSteps(ctx, out, selected, tx, execute, onStep); err != nil {
		invalidateRecoveryCache(w)
		return out, err
	}
	invalidateRecoveryCache(w)
	if a.family == "mysql" {
		if err = mysqlRepairAlterReadSQLMode(ctx, conn); err != nil {
			return out, markRepairTableAlterUnknown(out, err)
		}
	}
	if tx != nil {
		q = conn
	}
	after, err := readRepairAlterLayout(ctx, w, o, a.family, q, repairAlterReadVerification)
	if err == nil {
		err = verifyRepairTableAlter(o, before, after)
	}
	if err != nil {
		return out, markRepairTableAlterUnknown(out, err)
	}
	return out, nil
}

func markRepairTableAlterUnknown(units []repair.Unit, err error) error {
	err = fmt.Errorf("ALTER 已执行，无法核对目标列类型: %w", err)
	for i := range units {
		units[i].Status, units[i].Error, units[i].Selected = "unknown", err.Error(), false
	}
	return err
}

func verifyRepairTableAlter(o repair.Object, before, after repairAlterLayout) error {
	if !after.Exists || before.Identity != after.Identity || len(after.Columns) != len(before.Columns) {
		return fmt.Errorf("目标表身份或列清单发生变化，请重新生成并核对 ALTER SQL")
	}
	if before.TableAttributes != after.TableAttributes {
		return fmt.Errorf("目标表的索引、约束或表选项发生变化")
	}
	if after.Family == "xugu" && before.Description != after.Description {
		return fmt.Errorf("虚谷表的索引、约束或分区定义发生变化")
	}
	for i, current := range after.Columns {
		prior := before.Columns[i]
		if current.Info.Name != prior.Info.Name || current.Info.IsNullable != prior.Info.IsNullable {
			return fmt.Errorf("目标列 %s 的名称或可空性发生变化", prior.Info.Name)
		}
		want := o.TableAlterPlan.ColumnTypes[current.Info.Name]
		if want == "" {
			want = prior.Declaration
		}
		actualType, expectedType := canonicalRepairColumnType(after.Family, o.Schema, current.Declaration), canonicalRepairColumnType(after.Family, o.Schema, want)
		if after.Family == "oracle" && !oracleLengthSemantics.MatchString(expectedType) {
			actualType = oracleLengthSemantics.ReplaceAllString(actualType, ")")
		}
		if actualType != expectedType {
			return fmt.Errorf("列 %s 实际类型 %s 与计划类型 %s 不一致", current.Info.Name, current.Declaration, want)
		}
		if prior.Info.Comment != current.Info.Comment || prior.Info.Identity != current.Info.Identity || prior.Info.Generated != current.Info.Generated || prior.Info.Extra != current.Info.Extra ||
			strings.Join(strings.Fields(prior.OtherAttributes), " ") != strings.Join(strings.Fields(current.OtherAttributes), " ") {
			return fmt.Errorf("目标列 %s 的注释、生成规则或其他属性发生变化", prior.Info.Name)
		}
		if (current.HasCollation || isRepairAlterCharacterType(want)) && (prior.Charset != "" && prior.Charset != current.Charset || prior.Collation != "" && prior.Collation != current.Collation) {
			return fmt.Errorf("目标列 %s 的字符集或排序规则发生变化", prior.Info.Name)
		}
		if !repairAlterDefaultEquivalent(after.Family, prior.Info.Default, current.Info.Default, actualType) {
			return fmt.Errorf("目标列 %s 的默认值发生变化", prior.Info.Name)
		}
	}
	return nil
}

var mysqlRepairNumericType = regexp.MustCompile(`^(?:tinyint|smallint|mediumint|int|bigint|decimal|float|double)(?:\b|\()`)

func repairAlterDefaultEquivalent(family string, before, after *string, targetType string) bool {
	a, b := "", ""
	if before != nil {
		a = strings.TrimSpace(*before)
	}
	if after != nil {
		b = strings.TrimSpace(*after)
	}
	if a == b || (a == "" || strings.EqualFold(a, "NULL")) && (b == "" || strings.EqualFold(b, "NULL")) {
		return true
	}
	if family == "mysql" && mysqlRepairNumericType.MatchString(targetType) {
		// The catalog can emit the same numeric default with the new scale.
		aNumber, aOK := new(big.Rat).SetString(strings.Trim(a, "'"))
		bNumber, bOK := new(big.Rat).SetString(strings.Trim(b, "'"))
		return aOK && bOK && aNumber.Cmp(bNumber) == 0
	}
	return false
}

func mysqlRepairAlterReadSQLMode(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, "SET SESSION sql_mode='', sql_quote_show_create=1"); err != nil {
		return fmt.Errorf("设置目标列声明读取模式: %w", err)
	}
	return nil
}

func mysqlRepairAlterSetLockTimeout(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, "SET SESSION lock_wait_timeout=5"); err != nil {
		return fmt.Errorf("设置目标表元数据等待时间: %w", err)
	}
	return nil
}
