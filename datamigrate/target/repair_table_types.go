package target

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/internal/jdbcbridge"
)

func CheckRepairTableAbsent(ctx context.Context, w Writer, o repair.Object) error {
	schema, err := ResolveRepairSchema(ctx, w)
	if err != nil {
		return err
	}
	if schema != o.Schema || o.TargetName == "" {
		return fmt.Errorf("建表计划与原目标 Schema 或表名不一致")
	}
	var exists bool
	if oscar, ok := w.(*OscarWriter); ok {
		owner, err := oscarPartitionLiteral(schema)
		if err != nil {
			return err
		}
		name, err := oscarPartitionLiteral(o.TargetName)
		if err != nil {
			return err
		}
		count, e := oscar.bridge.QueryInt64(ctx, oscar.session, `SELECT COUNT(*) FROM SYS_CLASS c JOIN SYS_NAMESPACE n ON n.OID=c.RELNAMESPACE WHERE n.NSPNAME=`+owner+` AND c.RELNAME=`+name)
		exists, err = count != 0, e
		if err != nil {
			return fmt.Errorf("核对目标表状态: %w", err)
		}
	} else {
		a, err := repairAccess(w)
		if err != nil {
			return err
		}
		exists, err = inspectOrdinaryTable(ctx, a, schema, o.TargetName)
		if err != nil {
			return fmt.Errorf("核对目标表状态: %w", err)
		}
	}
	if exists {
		return fmt.Errorf("目标表 %s 已存在，请核对当前表结构", w.Dialect().QualifyTable(schema, o.TargetName))
	}
	return nil
}

// VerifyRepairTableTypes checks the edited declarations against the target
// catalog before marking the repair successful or allowing data continuation.
func VerifyRepairTableTypes(ctx context.Context, w Writer, o repair.Object) error {
	if o.TableTypePlan == nil || len(o.TableTypePlan.TargetTypes) == 0 {
		return fmt.Errorf("缺少已审阅的目标列类型")
	}
	actual, family, err := readRepairTableTypes(ctx, w, o)
	if err != nil {
		return fmt.Errorf("核对目标列类型: %w", err)
	}
	for name, expected := range o.TableTypePlan.TargetTypes {
		got, ok := actual[name]
		if !ok {
			return fmt.Errorf("目标表缺少列 %s，无法确认建表结果", name)
		}
		actualType := canonicalRepairColumnType(family, o.Schema, got)
		previewType := canonicalRepairColumnType(family, o.Schema, expected)
		if family == "oracle" && !oracleLengthSemantics.MatchString(previewType) {
			actualType = oracleLengthSemantics.ReplaceAllString(actualType, ")")
		}
		if actualType != previewType {
			return fmt.Errorf("列 %s 的实际类型为 %s，预览类型为 %s", name, got, expected)
		}
	}
	return nil
}

func readRepairTableTypes(ctx context.Context, w Writer, o repair.Object) (map[string]string, string, error) {
	out := make(map[string]string)
	if oscar, ok := w.(*OscarWriter); ok {
		reader, ok := oscar.bridge.(interface {
			MigrationColumns(context.Context, uint64, string, string) ([]jdbcbridge.MigrationColumn, error)
		})
		if !ok {
			return nil, "", fmt.Errorf("神通 JDBC 连接缺少列目录核验")
		}
		cols, err := reader.MigrationColumns(ctx, oscar.session, o.Schema, o.TargetName)
		if err != nil {
			return nil, "", err
		}
		for _, c := range cols {
			out[c.Name] = source.FormatColumnType(source.ColumnInfo{DataType: c.Type, Length: c.Size, Precision: c.Size, Scale: c.Scale, DateTimePrecision: c.Scale})
		}
		return out, "oscar", nil
	}
	a, err := repairAccess(w)
	if err != nil {
		return nil, "", err
	}
	if a.family == "postgres" {
		rows, err := a.db.QueryContext(ctx, `SELECT a.attname,pg_catalog.format_type(a.atttypid,a.atttypmod)
FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_class c ON c.oid=a.attrelid
JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
WHERE n.nspname=$1 AND c.relname=$2 AND a.attnum>0 AND NOT a.attisdropped`, o.Schema, o.TargetName)
		if err != nil {
			return nil, "", err
		}
		defer rows.Close()
		for rows.Next() {
			var name, declaration string
			if err := rows.Scan(&name, &declaration); err != nil {
				return nil, "", err
			}
			out[name] = declaration
		}
		return out, a.family, rows.Err()
	}
	if a.family == "oracle" {
		rows, err := a.db.QueryContext(ctx, `SELECT COLUMN_NAME,DATA_TYPE,NVL(DATA_TYPE_OWNER,''),NVL(CHAR_USED,''),
NVL(CHAR_LENGTH,0),NVL(DATA_LENGTH,0),NVL(DATA_PRECISION,0),NVL(DATA_SCALE,0)
FROM ALL_TAB_COLUMNS WHERE OWNER=:1 AND TABLE_NAME=:2`, o.Schema, o.TargetName)
		if err != nil {
			return nil, "", err
		}
		defer rows.Close()
		for rows.Next() {
			var c source.ColumnInfo
			var owner, semantics sql.NullString
			if err := rows.Scan(&c.Name, &c.DataType, &owner, &semantics, &c.Length, &c.DataLength, &c.Precision, &c.Scale); err != nil {
				return nil, "", err
			}
			c.CharUsed = semantics.String
			if c.DataType == "RAW" {
				c.Length = c.DataLength
			}
			declaration := source.FormatColumnType(c)
			if owner.Valid {
				declaration = w.Dialect().QualifyTable(owner.String, c.DataType)
			} else if c.DataType == "FLOAT" && c.Precision > 0 {
				declaration = fmt.Sprintf("FLOAT(%d)", c.Precision)
			}
			out[c.Name] = declaration
		}
		return out, a.family, rows.Err()
	}
	cols, err := inspectColumns(ctx, w, o.TargetName)
	if err != nil {
		return nil, "", err
	}
	for _, c := range cols {
		declaration := c.FormattedType
		if a.family == "dameng" {
			declaration = source.FormatColumnType(c)
		}
		out[c.Name] = declaration
	}
	if a.family == "sqlserver" {
		rows, err := a.db.QueryContext(ctx, `SELECT c.name,ts.name,t.name
FROM sys.columns c JOIN sys.tables tb ON tb.object_id=c.object_id JOIN sys.schemas s ON s.schema_id=tb.schema_id
JOIN sys.types t ON c.user_type_id=t.user_type_id JOIN sys.schemas ts ON ts.schema_id=t.schema_id
WHERE s.name=@p1 AND tb.name=@p2 AND t.is_user_defined=1`, o.Schema, o.TargetName)
		if err != nil {
			return nil, "", err
		}
		defer rows.Close()
		for rows.Next() {
			var name, owner, typ string
			if err := rows.Scan(&name, &owner, &typ); err != nil {
				return nil, "", err
			}
			out[name] = w.Dialect().QualifyTable(owner, typ)
		}
		if err := rows.Err(); err != nil {
			return nil, "", err
		}
	}
	return out, a.family, nil
}

var repairTypeQuoted = regexp.MustCompile(`"(?:""|[^"])*"|` + "`(?:``|[^`])*`" + `|'(?:''|[^'])*'|\[(?:\]\]|[^\]])+\]`)
var repairTypeSpace = regexp.MustCompile(`\s*([(),.\[\]])\s*`)
var repairTypeBase = regexp.MustCompile(`^([^([]+)(.*)$`)
var mysqlIntegerDisplayWidth = regexp.MustCompile(`^\([0-9]+\)`)
var defaultRepairDecimalScale = regexp.MustCompile(`^\(([0-9]+)\)$`)
var oracleLengthSemantics = regexp.MustCompile(` (?:char|byte)\)$`)
var simpleRepairTypeIdent = regexp.MustCompile(`^[\pL_][\pL\pN_$]*$`)
var repairTemporalType = regexp.MustCompile(`^(timestamp|time|datetime|datetime2|datetimeoffset)(?:\(([0-9]+)\))?\s*((?:with(?: local)?|without) time zone)?$`)

func canonicalRepairColumnType(family, schema, declaration string) string {
	// Normalize only syntax outside quoted identifiers and literal type
	// parameters, so enum labels and case-sensitive type names remain exact.
	var quoted []string
	declaration = repairTypeQuoted.ReplaceAllStringFunc(declaration, func(value string) string {
		quoted = append(quoted, value)
		return "\x00" + strconv.Itoa(len(quoted)-1) + "\x00"
	})
	declaration = strings.ToLower(strings.Join(strings.Fields(declaration), " "))
	declaration = repairTypeSpace.ReplaceAllString(declaration, "$1")
	for i, value := range quoted {
		if value[0] != '\'' {
			last := string(value[len(value)-1])
			identifier := strings.ReplaceAll(value[1:len(value)-1], last+last, last)
			folds := identifier == strings.ToLower(identifier)
			if family == "sqlserver" || family == "mysql" {
				folds = true
			}
			if family == "oracle" || family == "dameng" || family == "oscar" {
				folds = identifier == strings.ToUpper(identifier)
			}
			if folds && simpleRepairTypeIdent.MatchString(identifier) {
				value = strings.ToLower(identifier)
			} else {
				value = `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
			}
		}
		declaration = strings.ReplaceAll(declaration, "\x00"+strconv.Itoa(i)+"\x00", value)
	}
	if family == "postgres" {
		declaration = strings.TrimPrefix(declaration, "pg_catalog.")
		if schema == strings.ToLower(schema) {
			declaration = strings.TrimPrefix(declaration, schema+".")
		}
		if rest, ok := strings.CutPrefix(declaration, "timestamptz"); ok && (rest == "" || strings.HasPrefix(rest, "(")) {
			declaration = "timestamp" + rest + " with time zone"
		}
	}
	if family == "sqlserver" {
		declaration = strings.TrimPrefix(declaration, strings.ToLower(schema)+".")
	}
	if family == "oracle" && schema == strings.ToUpper(schema) {
		declaration = strings.TrimPrefix(declaration, strings.ToLower(schema)+".")
	}
	if repairTypeQuoted.MatchString(declaration) {
		return declaration
	}
	if temporal := repairTemporalType.FindStringSubmatch(declaration); len(temporal) != 0 {
		precision, zone := temporal[2], temporal[3]
		if zone == "without time zone" && family == "postgres" {
			zone = ""
		}
		if precision == "" {
			switch family {
			case "postgres", "oracle", "dameng":
				precision = "6"
			case "mysql":
				precision = "0"
			case "sqlserver":
				if temporal[1] != "timestamp" && temporal[1] != "datetime" {
					precision = "7"
				}
			}
		}
		return temporal[1] + "(" + precision + ")" + zone
	}
	parts := repairTypeBase.FindStringSubmatch(declaration)
	if len(parts) == 0 {
		return declaration
	}
	base, suffix := parts[1], parts[2]
	if family == "postgres" {
		switch base {
		case "float4":
			base = "real"
		case "float8":
			base = "double precision"
		case "bool":
			base = "boolean"
		case "bpchar":
			base = "char"
		}
	}
	switch base {
	case "integer", "int4":
		base = "int"
	case "int2":
		base = "smallint"
	case "int8":
		base = "bigint"
	case "character varying":
		base = "varchar"
	case "character":
		base = "char"
	case "double precision":
		if family == "mysql" {
			base = "double"
		}
	case "numeric", "decimal", "dec":
		base = "decimal"
		if family == "oracle" || family == "dameng" {
			base = "number"
		}
	}
	if base == "number" || base == "decimal" {
		suffix = defaultRepairDecimalScale.ReplaceAllString(suffix, "($1,0)")
		if base == "decimal" && suffix == "" {
			switch family {
			case "mysql":
				suffix = "(10,0)"
			case "sqlserver":
				suffix = "(18,0)"
			}
		}
	}
	if family == "oracle" {
		switch base {
		case "int", "smallint":
			return "number(38,0)"
		case "varchar":
			base = "varchar2"
		case "float":
			if suffix == "" {
				suffix = "(126)"
			}
		}
	}
	if family == "sqlserver" && (base == "float" || base == "double precision") && suffix == "" {
		return "float(53)"
	}
	if family == "sqlserver" && suffix == "" {
		switch base {
		case "varchar", "nvarchar", "char", "nchar", "varbinary", "binary":
			suffix = "(1)"
		}
	}
	if family == "mysql" {
		switch base {
		case "boolean", "bool":
			base = "tinyint"
		case "int", "tinyint", "smallint", "mediumint", "bigint":
			suffix = strings.TrimSpace(mysqlIntegerDisplayWidth.ReplaceAllString(suffix, ""))
			if suffix != "" {
				suffix = " " + suffix
			}
		default:
			for _, integer := range []string{"int", "tinyint", "smallint", "mediumint", "bigint", "integer"} {
				if rest, ok := strings.CutPrefix(base, integer+" "); ok {
					base = integer
					if base == "integer" {
						base = "int"
					}
					suffix = " " + rest + suffix
					break
				}
			}
		}
	}
	return base + suffix
}

func executeOscarTableTypeRepair(ctx context.Context, w *OscarWriter, o repair.Object, units []repair.Unit, onStep func([]repair.Unit) error) ([]repair.Unit, error) {
	out := slices.Clone(units)
	selected, err := selectedRepairSteps(out)
	if err != nil {
		return out, err
	}
	err = runRepairSteps(ctx, out, selected, nil, func(i int) error { return execOscarObserved(ctx, w, out[i].SQL) }, onStep)
	if err == nil && o.PartitionPlan != nil {
		actual, e := w.InspectPartitionTable(ctx, o.TargetName)
		if e != nil {
			return out, e
		}
		if err = partition.Equivalent(o.PartitionPlan.Target, actual); err == nil {
			err = VerifyPartitionKeyColumns(ctx, w, o.TargetName, o.PartitionPlan)
		}
	}
	return out, err
}
