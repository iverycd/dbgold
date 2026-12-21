package dialect

import (
	"fmt"
	"math"
	"regexp"
	"strings"

	"dbgold/datamigrate/coldefault"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
)

// PostgresDialect 实现 PostgreSQL 系目标库(postgres/gaussdb/seabox/highgo/vastbase/gbase/kingbase)的 SQL 生成。
// 行为与重构前散落在 migrator.go / report.go / target 的 PG 拼串逻辑逐字符等价。
//
// gaussdb / seabox 与 PG 仅在「函数默认值映射」和「视图 UUID 函数」上有差异,
// 通过 name 字段区分,共用同一套拼串逻辑。
type PostgresDialect struct {
	name string // "postgres" | "gaussdb" | "seabox"
}

// NewPostgres 创建 PostgreSQL 系方言。
func NewPostgres(dbType string) *PostgresDialect {
	if dbType == "" {
		dbType = "postgres"
	}
	return &PostgresDialect{name: dbType}
}

func (d *PostgresDialect) Name() string { return d.name }

func (d *PostgresDialect) Caps() Capabilities {
	return Capabilities{
		UsesSequences:       true,
		IdentityInsert:      false,
		SupportsDistribute:  d.name == "gaussdb",
		SupportsChangeOwner: true,
	}
}

func (d *PostgresDialect) QuoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func (d *PostgresDialect) QualifyTable(schema, table string) string {
	if schema == "" {
		return d.QuoteIdent(table)
	}
	return d.QuoteIdent(schema) + "." + d.QuoteIdent(table)
}

// ShouldScaleOracleChar 只选择普通 varchar 和显式启用的 char，手工类型优先。
func ShouldScaleOracleChar(col source.ColumnInfo, opt TypeOpt) bool {
	if opt.CharLengthMultiplier <= 1 || opt.CharInLength || opt.UseNvarchar2 ||
		opt.TargetColumnTypes[col.Name] != "" || col.RepairTargetType != "" {
		return false
	}
	base := typemap.OraclePGBaseType(col.DataType)
	return base == "VARCHAR" || base == "CHAR" && opt.ScaleFixedChar
}

// ScaledOracleCharLength 返回 Oracle → PG 的目标长度及是否放大。
func ScaledOracleCharLength(col source.ColumnInfo, opt TypeOpt) (int64, bool) {
	if col.Length <= 0 || !ShouldScaleOracleChar(col, opt) {
		return col.Length, false
	}
	// 倍数最多一位小数。用整数向上取整，避免 100 × 1.1 误算成 111。
	tenths := int64(math.Round(opt.CharLengthMultiplier * 10))
	return (col.Length*tenths + 9) / 10, true
}

func (d *PostgresDialect) MapType(col source.ColumnInfo, srcType string, opt TypeOpt) string {
	if m, ok := typemap.Get(srcType, d.name); ok {
		if srcType == "oracle" && source.IsPGFamily(d.name) {
			if typ := opt.TargetColumnTypes[col.Name]; typ != "" {
				return typ
			}
			if col.RepairTargetType != "" {
				return col.RepairTargetType
			}
			col.Length, _ = ScaledOracleCharLength(col, opt)
		}
		mapped := m(col, opt.CharInLength, opt.UseNvarchar2)
		if _, spatial := source.MySQLSpatialSubtype(col.DataType); srcType == "mysql" && spatial && opt.SpatialSchema != "" {
			return d.QuoteIdent(opt.SpatialSchema) + "." + d.QuoteIdent("geometry") + strings.TrimPrefix(mapped, "geometry")
		}
		return mapped
	}
	// 兜底:理论上不会发生(注册表已覆盖所有受支持组合)
	return col.DataType
}

var reBitLiteral = regexp.MustCompile(`(?i)^b'[01]+'$`)

// CreateTableStatements 复刻 migrator.buildCreateTableDDL(行242-289)的 PG 拼串逻辑。
func (d *PostgresDialect) CreateTableStatements(schema string, info *source.TableDDLInfo, srcType string, opt TypeOpt, name NameFunc) ([]Statement, error) {
	var cols []string
	for _, col := range info.Columns {
		_, spatial := source.MySQLSpatialSubtype(col.DataType)
		spatial = spatial && srcType == "mysql"
		if spatial {
			if err := ValidateMySQLSpatialColumn(col); err != nil {
				return nil, fmt.Errorf("%s.%s: %w", info.TableName, col.Name, err)
			}
			if opt.SpatialSchema == "" {
				return nil, fmt.Errorf("%s.%s: MySQL 空间类型 %s 尚未完成目标空间能力检测", info.TableName, col.Name, col.DataType)
			}
		}
		pgType := opt.TargetColumnTypes[col.Name]
		if pgType == "" {
			pgType = d.MapType(col, srcType, opt)
		}
		colDef := fmt.Sprintf(`%s %s`, d.QuoteIdent(name(col.Name)), pgType)
		if !col.IsNullable {
			colDef += " NOT NULL"
		}
		if col.Default != nil && col.Extra != "auto_increment" {
			def := coldefault.Strip(srcType, *col.Default)
			ready := false
			if srcType == "sqlserver" {
				var err error
				def, ready, err = sqlServerPGDefault(*col.Default)
				if err != nil {
					return nil, fmt.Errorf("%s.%s: %w", info.TableName, col.Name, err)
				}
			} else if srcType == "dameng" {
				var err error
				def, ready, err = damengPGDefault(*col.Default, pgType)
				if err != nil {
					return nil, fmt.Errorf("%s.%s: %w", info.TableName, col.Name, err)
				}
			}
			// MySQL 位串字面量 b'0' / b'1' → PostgreSQL B'0' / B'1'
			if ready {
				// Complete literals and adapted numeric booleans already are SQL.
				// Do not classify a quoted 'NULL' or 'TRUE' as a keyword.
				colDef += " DEFAULT " + def
			} else if reBitLiteral.MatchString(def) {
				colDef += fmt.Sprintf(" DEFAULT B'%s'", def[2:len(def)-1])
			} else if isFunctionDefault(def) {
				colDef += fmt.Sprintf(" DEFAULT %s", d.functionDefault(def))
			} else {
				colDef += fmt.Sprintf(" DEFAULT '%s'", strings.ReplaceAll(def, "'", "''"))
			}
		}
		if spatial && col.SpatialSRID != nil && *col.SpatialSRID == 0 {
			// PostGIS's typmod SRID zero means unrestricted; MySQL SRID 0 is
			// an explicit restriction, so preserve it with a CHECK as well.
			colDef += fmt.Sprintf(" CHECK (%s.%s(%s) = 0)", d.QuoteIdent(opt.SpatialSchema), d.QuoteIdent("st_srid"), d.QuoteIdent(name(col.Name)))
		}
		cols = append(cols, "  "+colDef)
	}
	tblName := name(info.TableName)
	qualifiedName := d.QualifyTable(schema, tblName)
	dropSQL := "DROP TABLE IF EXISTS " + qualifiedName
	if !opt.RestrictTableDrop {
		dropSQL += " CASCADE"
	}
	suffix := ""
	if d.name == "gaussdb" && len(opt.GaussDBDistribution) > 0 {
		keys := make([]string, len(opt.GaussDBDistribution))
		for i, key := range opt.GaussDBDistribution {
			keys[i] = d.QuoteIdent(key)
		}
		suffix = " DISTRIBUTE BY HASH (" + strings.Join(keys, ", ") + ")"
	}
	createSQL := fmt.Sprintf("CREATE TABLE %s (\n%s\n)%s;", qualifiedName, strings.Join(cols, ",\n"), suffix)
	return []Statement{{SQL: dropSQL}, {SQL: createSQL}}, nil
}

// ValidateMySQLSpatialColumn rejects expressions that cannot safely be replayed
// as PostgreSQL SQL, before the migrator executes a destructive table DDL.
func ValidateMySQLSpatialColumn(col source.ColumnInfo) error {
	if _, ok := source.MySQLSpatialSubtype(col.DataType); !ok {
		return nil
	}
	if col.SpatialSRID != nil && *col.SpatialSRID > 999999 {
		return fmt.Errorf("空间列 SRID %d 超出目标支持范围 0..999999，不能原样保留", *col.SpatialSRID)
	}
	extra := strings.ToUpper(col.Extra)
	if strings.TrimSpace(col.Generated) != "" || strings.Contains(extra, "VIRTUAL GENERATED") || strings.Contains(extra, "STORED GENERATED") {
		return fmt.Errorf("空间生成列表达式不支持自动转换")
	}
	if col.Default != nil {
		def := strings.TrimSpace(*col.Default)
		for strings.HasPrefix(def, "(") && strings.HasSuffix(def, ")") {
			def = strings.TrimSpace(def[1 : len(def)-1])
		}
		if !strings.EqualFold(def, "NULL") {
			return fmt.Errorf("空间列默认表达式不支持自动转换: %s", *col.Default)
		}
	}
	return nil
}

// isFunctionDefault 判断默认值是否为函数或关键字(不应加引号)。
// 复刻 migrator.isFunctionDefault(行696)。
func isFunctionDefault(def string) bool {
	upper := strings.ToUpper(strings.TrimSpace(def))
	keywords := []string{
		"CURRENT_TIMESTAMP", "NOW()", "CURRENT_DATE", "CURRENT_TIME",
		"NULL", "TRUE", "FALSE",
	}
	for _, kw := range keywords {
		if upper == kw {
			return true
		}
	}
	return strings.HasSuffix(upper, ")")
}

// functionDefault 将函数默认值映射到目标库等价形式。
// 复刻 migrator.pgFunctionDefault(行712),按方言名分支处理 UUID 函数。
func (d *PostgresDialect) functionDefault(def string) string {
	upper := strings.ToUpper(strings.TrimSpace(def))
	switch upper {
	case "CURRENT_TIMESTAMP", "NOW()", "GETDATE()":
		return "CURRENT_TIMESTAMP"
	case "CURRENT_DATE":
		return "CURRENT_DATE"
	case "CURRENT_TIME":
		return "CURRENT_TIME"
	case "NULL":
		return "NULL"
	case "TRUE":
		return "TRUE"
	case "FALSE":
		return "FALSE"
	case "NEWID()", "UUID()":
		switch d.name {
		case "gaussdb":
			return "uuid()"
		case "seabox":
			return "sys_guid()"
		default:
			return "gen_random_uuid()"
		}
	default:
		return def
	}
}
