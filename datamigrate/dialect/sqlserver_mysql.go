package dialect

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"
)

// SQLServerMySQLTablePlan keeps target declarations separate from the original
// source snapshot. Both the repair inventory and the DDL use this same plan.
type SQLServerMySQLTablePlan struct {
	Columns    []source.ColumnInfo
	Statements []Statement
	Warnings   []valueconv.MigrationWarning
}

// SQLServerMySQLIdentityNext returns the source lower bound for an ascending
// MySQL counter. A deleted high ID must not cause its value to be reused.
func SQLServerMySQLIdentityNext(id *source.IdentityInfo) (int64, error) {
	if id == nil {
		return 0, fmt.Errorf("缺少可表示的 IDENTITY 种子、步长或最后值")
	}
	if id.Increment != 1 {
		return 0, fmt.Errorf("IDENTITY 步长为 %d，MySQL 无法按列保留该步长", id.Increment)
	}
	next := id.Seed
	if id.Last != nil {
		if *id.Last == math.MaxInt64 {
			return 0, fmt.Errorf("IDENTITY 下一值超出 BIGINT 范围")
		}
		next = max(next, *id.Last+1)
	}
	if next < 1 {
		return 0, fmt.Errorf("IDENTITY 下一值 %d 无法作为 MySQL 自增起点", next)
	}
	return next, nil
}

func (d *MySQLDialect) PlanSQLServerMySQLTable(schema string, info *source.TableDDLInfo, opt TypeOpt, name NameFunc) (*SQLServerMySQLTablePlan, error) {
	if info == nil || len(info.Columns) == 0 {
		return nil, fmt.Errorf("SQL Server 源表缺少列元数据")
	}
	if name == nil {
		name = func(s string) string { return s }
	}
	table := name(info.TableName)
	if !validOscarMySQLName(table) || schema != "" && !validOscarMySQLName(schema) || strings.ContainsAny(table+schema, "./\\") {
		return nil, fmt.Errorf("目标 MySQL 表名或数据库名无效 %q.%q", schema, table)
	}
	if len(info.Columns) > 1017 {
		return nil, fmt.Errorf("表 %s 超出 InnoDB 的 1017 列上限", info.TableName)
	}
	p := &SQLServerMySQLTablePlan{Columns: append([]source.ColumnInfo(nil), info.Columns...)}
	warn := func(column, reason string) {
		p.Warnings = append(p.Warnings, valueconv.MigrationWarning{Table: info.TableName, Column: column, Reason: reason, Count: 1})
	}
	var auto string
	var definitions []string
	seen := make(map[string]bool, len(info.Columns))
	var declaredBytes int64
	for i, col := range info.Columns {
		column := name(col.Name)
		key := strings.ToLower(column)
		if !validOscarMySQLName(column) || seen[key] {
			return nil, fmt.Errorf("表 %s 的目标列名 %q 无效或冲突", info.TableName, column)
		}
		seen[key] = true
		typ, err := tableColumnType(opt, col, func() (string, error) { return typemap.SQLServerToMySQLChecked(col) })
		if err != nil {
			return nil, fmt.Errorf("表 %s: %w", info.TableName, err)
		}
		target := &p.Columns[i]
		target.DataType, target.Default, target.Generated = typ, nil, ""
		def := "  " + d.QuoteIdent(column) + " " + typ
		if !col.IsNullable {
			def += " NOT NULL"
		}
		if col.Generated != "" {
			warn(col.Name, "计算列按普通列保存当前值，后续变更不会重新计算")
		}
		switch strings.ToLower(col.DataType) {
		case "datetimeoffset":
			warn(col.Name, "目标 DATETIME(6) 无法存储时区偏移，仅支持迁移空值")
		case "time", "datetime2":
			if col.DateTimePrecision > 6 {
				warn(col.Name, "目标小数秒精度为 6 位，无法保存 100 纳秒精度")
			}
		case "rowversion", "timestamp":
			warn(col.Name, "行版本号按 VARBINARY(8) 保存当前值，后续更新不会自动生成版本号")
		case "char", "nchar":
			warn(col.Name, "使用 VARCHAR 保留已有尾随空格，后续写入不再自动补空格")
		case "binary":
			if col.Length > 255 {
				warn(col.Name, "使用 VARBINARY 保留已有二进制值，后续写入不再自动补零")
			}
		}
		if col.Extra == "auto_increment" || col.IdentityInfo != nil {
			next, idErr := SQLServerMySQLIdentityNext(col.IdentityInfo)
			if opt.SQLServerMySQLNonUnitAuto {
				idErr = fmt.Errorf("目标服务器自增步长或偏移不为 1")
			}
			bits := map[string]int{"smallint": 15, "int": 31, "bigint": 63}[strings.ToLower(typ)]
			if idErr == nil && (bits == 0 || next > int64((uint64(1)<<bits)-1) || col.IsNullable || auto != "") {
				idErr = fmt.Errorf("目标列 %s 不支持该 IDENTITY 定义或下一值 %d", typ, next)
			}
			if idErr != nil {
				warn(col.Name, idErr.Error()+"，保留原值并省略 AUTO_INCREMENT")
				target.Extra, target.IdentityInfo, target.Identity = "", nil, ""
			} else {
				target.Extra = "auto_increment"
				auto = column
				def += " AUTO_INCREMENT"
			}
		} else if col.Default != nil {
			literal, err := sqlServerMySQLDefault(col, strings.ToLower(typ))
			if err != nil {
				warn(col.Name, fmt.Sprintf("已省略默认值 %q，%v，保留原可空性", *col.Default, err))
				p.Warnings[len(p.Warnings)-1].SourceDDL = *col.Default
			} else if literal != "" {
				def += " DEFAULT " + literal
				target.Default = &literal
			}
		}
		// Count the SQL-layer utf8mb4 and binary declarations, including the
		// length prefix. This guard runs before either DROP or CREATE.
		declaredBytes += sqlServerMySQLColumnBytes(strings.ToLower(typ))
		definitions = append(definitions, def)
	}
	if declaredBytes > 65535 {
		return nil, fmt.Errorf("表 %s 的目标列声明长度 %d 超过 MySQL 65535 字节行长度上限", table, declaredBytes)
	}
	if auto != "" {
		definitions = append(definitions, "  KEY "+d.QuoteIdent("__migration_auto")+" ("+d.QuoteIdent(auto)+")")
	}
	qualified := d.QualifyTable(schema, table)
	p.Statements = []Statement{
		{SQL: "DROP TABLE IF EXISTS " + qualified},
		{SQL: "CREATE TABLE " + qualified + " (\n" + strings.Join(definitions, ",\n") + "\n) ENGINE=InnoDB ROW_FORMAT=DYNAMIC DEFAULT CHARSET=utf8mb4"},
	}
	return p, nil
}

func sqlServerMySQLColumnBytes(typ string) int64 {
	base, args, _ := strings.Cut(typ, "(")
	n, _ := strconv.ParseInt(strings.TrimSuffix(args, ")"), 10, 64)
	switch base {
	case "char", "varchar", "binary", "varbinary":
		if strings.HasSuffix(base, "char") {
			n *= 4
		}
		if strings.HasPrefix(base, "var") {
			if n > 255 {
				return n + 2
			}
			return n + 1
		}
		return n
	case "tinyint":
		return 1
	case "smallint":
		return 2
	case "date":
		return 3
	case "int", "float":
		return 4
	case "time":
		return 6
	case "longblob", "longtext":
		return 12
	case "decimal":
		p, s, _ := strings.Cut(strings.TrimSuffix(args, ")"), ",")
		precision, _ := strconv.Atoi(p)
		scale, _ := strconv.Atoi(s)
		bytes := func(n int) int { return n/9*4 + (n%9*4+8)/9 }
		return int64(bytes(precision-scale) + bytes(scale))
	default:
		return 8
	}
}

// sqlServerMySQLDefault recognizes only complete expressions. A quoted keyword
// (e.g. N'NULL') is a value, and its original quotes must not be encoded twice.
func sqlServerMySQLDefault(col source.ColumnInfo, typ string) (string, error) {
	tokens, err := sqlsyntax.LexTSQL(*col.Default)
	if err != nil {
		return "", err
	}
	tokens = oracleMySQLUnwrap(tokens)
	if len(tokens) == 1 && tokens[0].Is("NULL") {
		if !col.IsNullable {
			return "", fmt.Errorf("非空列不能使用 DEFAULT NULL")
		}
		return "", nil
	}
	if isNoDefaultType(typ) {
		return "", fmt.Errorf("目标 %s 不支持兼容 MySQL 5.7 的非空默认值", typ)
	}
	if len(tokens) == 3 && (tokens[0].Is("GETDATE") || tokens[0].Is("SYSDATETIME")) && tokens[1].Is("(") && tokens[2].Is(")") {
		if strings.HasPrefix(typ, "datetime") {
			return "CURRENT_TIMESTAMP" + strings.TrimPrefix(typ, "datetime"), nil
		}
		return "", fmt.Errorf("目标 %s 不支持该时间函数", typ)
	}
	if len(tokens) == 2 && tokens[0].Is("N") && tokens[1].Kind == 's' {
		tokens = tokens[1:]
	}
	if len(tokens) == 1 && tokens[0].Kind == 's' && oracleMySQLNumericType(typ) {
		raw := strings.TrimSpace(tokens[0].Value)
		if err := oracleMySQLValidateNumber(raw, typ); err != nil {
			return "", err
		}
		return raw, nil
	}
	literal, err := oscarMySQLDefaultLiteral(tokens, typ)
	if err != nil {
		return "", err
	}
	if literal == "" {
		return "", fmt.Errorf("不支持等价转换到目标 %s", typ)
	}
	return literal, nil
}
