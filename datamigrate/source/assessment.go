package source

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// The assessment never needs a DSN or a raw connection outside the adapter.
// Promoted methods cover readers that embed one of the ordinary SQL readers.
type assessmentCatalog interface {
	assessmentScope() (*sql.DB, string)
}

func (r *MySQLReader) assessmentScope() (*sql.DB, string)     { return r.db, r.dbName }
func (r *PostgresReader) assessmentScope() (*sql.DB, string)  { return r.db, r.schema }
func (r *OracleReader) assessmentScope() (*sql.DB, string)    { return r.db, r.owner }
func (r *DaMengReader) assessmentScope() (*sql.DB, string)    { return r.db, r.schema }
func (r *SQLServerReader) assessmentScope() (*sql.DB, string) { return r.db, "" }

// Only the Dameng and Oracle SQL Server adapters bind views to dbo.
func (r *SQLServerDamengReader) assessmentScope() (*sql.DB, string) { return r.db, "dbo" }

func AssessmentSourceVersion(ctx context.Context, r Reader) (string, error) {
	c, ok := r.(assessmentCatalog)
	if !ok {
		return "", fmt.Errorf("当前驱动未提供版本读取接口")
	}
	db, _ := c.assessmentScope()
	return AssessmentVersion(ctx, db, r.DBType())
}

func AssessmentVersion(ctx context.Context, db *sql.DB, product string) (string, error) {
	var q string
	switch {
	case IsPGFamily(product), product == "mysql":
		q = "SELECT VERSION()"
	case product == "oracle":
		q = "SELECT VERSION FROM PRODUCT_COMPONENT_VERSION WHERE PRODUCT LIKE 'Oracle%' AND ROWNUM=1"
	case product == "sqlserver":
		q = "SELECT CONVERT(varchar(128),SERVERPROPERTY('ProductVersion'))"
	case product == "dameng":
		q = "SELECT BANNER FROM V$VERSION WHERE ROWNUM = 1"
	default:
		return "", fmt.Errorf("当前驱动未提供版本读取接口")
	}
	var v string
	err := db.QueryRowContext(ctx, q).Scan(&v)
	return v, err
}

// AssessmentTableDDLInfos reads one batch of ordinary MySQL column metadata.
// Missing tables and targets with specialized readers use the caller's
// single-table fallback. Never return a partial batch after a catalog error.
func (r *MySQLReader) AssessmentTableDDLInfos(ctx context.Context, tables []string) (map[string]*TableDDLInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(tables) == 0 || r.oracleTarget || r.xuguTarget {
		return nil, nil
	}
	wanted := make(map[string]bool, len(tables))
	args := make([]any, 1, len(tables)+1)
	args[0] = r.dbName
	for _, table := range tables {
		if !wanted[table] {
			wanted[table] = true
			args = append(args, table)
		}
	}
	marks := strings.Repeat("?,", len(wanted)-1) + "?"
	rows, err := r.queryContext(ctx, `SELECT TABLE_SCHEMA, TABLE_NAME, `+mysqlDDLColumnFields+`
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME IN (`+marks+`)
		ORDER BY TABLE_NAME, ORDINAL_POSITION`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]*TableDDLInfo, len(wanted))
	for rows.Next() {
		var schema, table string
		col, err := scanMySQLDDLColumn(rows, &schema, &table)
		if err != nil {
			return nil, err
		}
		// The catalog collation may also match a different spelling.
		if schema != r.dbName || !wanted[table] {
			continue
		}
		info := result[table]
		if info == nil {
			info = &TableDDLInfo{TableName: table}
			result[table] = info
		}
		info.Columns = append(info.Columns, col)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, info := range result {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := r.loadMySQLSpatialSRIDs(ctx, info); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// AssessmentPartitionIndexes includes the primary key and its local key order
// alongside secondary indexes, without reading keys of unrelated tables.
func (r *MySQLReader) AssessmentPartitionIndexes(ctx context.Context, table string) ([]IndexInfo, error) {
	if table == "" {
		return nil, fmt.Errorf("缺少分区表名")
	}
	return r.getIndexes(ctx, false, false, table)
}

// Do not fetch definitions of unrelated views or execute the supplied name.
func AssessmentView(ctx context.Context, r Reader, name string) (ViewInfo, error) {
	var v ViewInfo
	c, ok := r.(assessmentCatalog)
	if !ok {
		return v, fmt.Errorf("当前驱动不支持按名称读取视图定义")
	}
	db, scope := c.assessmentScope()
	// The MySQL and PG pickers list unqualified names from the entire database.
	// Use the same single-name resolver so duplicate schemas remain ambiguous.
	if r.DBType() == "sqlserver" && scope == "" {
		var views []ViewInfo
		var err error
		switch reader := r.(type) {
		case *SQLServerMySQLReader:
			views, err = reader.SQLServerMySQLViews(ctx, []string{name})
		case *SQLServerReader:
			views, err = WrapSQLServerForMySQL(reader).SQLServerMySQLViews(ctx, []string{name})
		default:
			return v, fmt.Errorf("当前驱动无法确认 SQL Server 视图的 Schema")
		}
		if err != nil {
			return v, err
		}
		if len(views) == 0 {
			return v, fmt.Errorf("源端未找到指定视图")
		}
		return views[0], nil
	}
	var q string
	switch {
	case IsPGFamily(r.DBType()):
		q = "SELECT definition FROM pg_views WHERE schemaname=$1 AND viewname=$2"
	case r.DBType() == "mysql":
		q = "SELECT VIEW_DEFINITION FROM information_schema.VIEWS WHERE TABLE_SCHEMA=? AND TABLE_NAME=?"
	case r.DBType() == "oracle":
		q = "SELECT TEXT FROM ALL_VIEWS WHERE OWNER=:1 AND VIEW_NAME=:2"
	case r.DBType() == "dameng":
		q = "SELECT TEXT FROM ALL_VIEWS WHERE OWNER=? AND VIEW_NAME=?"
	case r.DBType() == "sqlserver":
		q = "SELECT OBJECT_DEFINITION(v.object_id) FROM sys.views v JOIN sys.schemas s ON v.schema_id=s.schema_id WHERE s.name=@p1 AND v.name=@p2 AND v.is_ms_shipped=0"
	default:
		return v, fmt.Errorf("当前驱动不支持按名称读取视图定义")
	}
	var def sql.NullString
	if err := db.QueryRowContext(ctx, q, scope, name).Scan(&def); err != nil {
		return v, err
	}
	if !def.Valid || def.String == "" {
		return v, fmt.Errorf("源端未返回视图定义")
	}
	return ViewInfo{ViewName: name, Definition: def.String}, nil
}

// SpecialValueChecks returns only the existence of known edge cases. Aggregate
// flags keep individual values out of reports and scan each source table once.
type SpecialValueCheck struct {
	RuleID string
	Column string
	Risk   string
	Found  bool
}

func SpecialValueChecks(ctx context.Context, r Reader, info *TableDDLInfo) ([]SpecialValueCheck, error) {
	reader, ok := r.(assessmentCatalog)
	if !ok {
		return nil, fmt.Errorf("源驱动不支持特殊值探测")
	}
	db, schema := reader.assessmentScope()
	quote := crossQuote
	mysql := r.DBType() == "mysql"
	if mysql {
		quote = mysqlOracleIdent
	} else if !IsPGFamily(r.DBType()) {
		return nil, fmt.Errorf("仅支持 MySQL 与 PG 内核源库的特殊值探测")
	}
	var checks []SpecialValueCheck
	var exprs []string
	for _, col := range info.Columns {
		if col.Generated != "" || col.TypeSchema != "" && col.TypeSchema != "pg_catalog" {
			continue
		}
		name := quote(col.Name)
		typ, _, _ := strings.Cut(strings.ToLower(col.DataType), "(")
		var predicate, risk, rule string
		if mysql {
			switch typ {
			case "date", "datetime", "timestamp":
				rule = "values.zero_date"
				predicate = "YEAR(" + name + ")=0 OR MONTH(" + name + ")=0 OR DAYOFMONTH(" + name + ")=0"
				risk = "年月日含零的日期"
			}
		} else {
			switch typ {
			case "date", "timestamp", "timestamptz", "timestamp without time zone", "timestamp with time zone":
				rule = "values.infinite_date"
				predicate = "NOT pg_catalog.isfinite(" + name + ")"
				risk = "无穷日期或时间"
			case "float4", "float8", "real", "double precision", "numeric", "decimal":
				rule = "values.nonfinite_number"
				predicate = "CAST(" + name + " AS text) IN ('NaN','Infinity','-Infinity')"
				risk = "NaN 或无穷数值"
			}
		}
		if predicate == "" {
			continue
		}
		checks = append(checks, SpecialValueCheck{Column: col.Name, Risk: risk, RuleID: rule})
		exprs = append(exprs, "COALESCE(MAX(CASE WHEN "+predicate+" THEN 1 ELSE 0 END),0)")
	}
	if len(checks) == 0 {
		return nil, nil
	}
	q := "SELECT " + strings.Join(exprs, ",") + " FROM " + quote(schema) + "." + quote(info.TableName)
	dest := make([]any, len(checks))
	for i := range checks {
		dest[i] = &checks[i].Found
	}
	if err := db.QueryRowContext(ctx, q).Scan(dest...); err != nil {
		return nil, err
	}
	return checks, nil
}
