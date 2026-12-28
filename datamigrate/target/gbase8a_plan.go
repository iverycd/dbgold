package target

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"
)

type GBase8aDistribution = dialect.GBase8aDistribution

type GBase8aAutoRange struct {
	Min, Max, Next string
	SourceErr      error
}

type GBase8aTablePlan struct {
	Statements    []dialect.Statement
	Warnings      []dialect.GBase8aWarning
	ColumnTypes   map[string]string
	NativeAuto    string
	CheckValues   bool
	emptyTextRisk error
	columns       map[string]valueconv.GBase8aColumn
	expected      []source.ColumnInfo
	comment       string
	distribution  GBase8aDistribution
}

func (w *GBase8aWriter) PlanTable(ctx context.Context, info *source.TableDDLInfo, dist GBase8aDistribution, appendExisting, skipTargetConstraints bool, auto ...GBase8aAutoRange) (GBase8aTablePlan, error) {
	var p GBase8aTablePlan
	if info == nil || len(info.Columns) == 0 {
		return p, fmt.Errorf("源表缺少列定义")
	}
	if err := ctx.Err(); err != nil {
		return p, err
	}
	p.columns = make(map[string]valueconv.GBase8aColumn, len(info.Columns))
	warn := func(column, reason string) {
		p.Warnings = append(p.Warnings, dialect.GBase8aWarning{Column: column, Reason: reason})
	}
	if appendExisting {
		if dist.Mode != "" || len(dist.Columns) > 0 {
			return p, fmt.Errorf("仅数据迁移不能变更目标表分布")
		}
		if err := w.planGBase8aAppend(ctx, info, &p, skipTargetConstraints); err != nil {
			return p, err
		}
	} else {
		for _, c := range info.Columns {
			if !strings.Contains(strings.ToLower(c.Extra), "auto_increment") {
				continue
			}
			if reason := w.gbase8aAutoReason(info, c, dist, auto); reason != "" {
				warn(c.Name, fmt.Sprintf("自增列 %s 已改为普通数值列。%s。后续写入需显式提供 ID。", c.Name, reason))
			} else {
				if p.NativeAuto != "" {
					return p, fmt.Errorf("每表只能有一个原生自增列")
				}
				p.NativeAuto = c.Name
			}
		}
		stmts, types, warnings, err := dialect.NewGBase8a().PlanTable(w.schema, info, dist, p.NativeAuto)
		if err != nil {
			return p, err
		}
		p.Statements, p.ColumnTypes = stmts, types
		p.expected, p.comment, p.distribution = info.Columns, info.Comment, dist
		p.Warnings = append(p.Warnings, warnings...)
		for _, c := range info.Columns {
			kind, _, _ := strings.Cut(types[c.Name], "(")
			v := valueconv.GBase8aColumn{Kind: kind, Length: c.Length, Precision: c.Precision, Scale: c.Scale, Charset: "utf8mb4", Auto: c.Name == p.NativeAuto}
			switch kind {
			case "VARCHAR":
				// A zero-length MySQL declaration becomes VARCHAR(1). Verify
				// the capacity of the actual DDL, not the original source width.
				if _, err := fmt.Sscanf(types[c.Name], "VARCHAR(%d)", &v.Length); err != nil {
					return p, err
				}
				v.ZeroLengthChar = source.IsMySQLZeroLengthChar(c)
			case "BLOB":
				v.Length = 32767
			case "LONGBLOB":
				v.Length = 67108864
			case "TEXT":
				v.Length = 8191
			case "LONGTEXT":
				v.Length = 16777216
			case "DECIMAL":
				if _, err := fmt.Sscanf(types[c.Name], "DECIMAL(%d,%d)", &v.Precision, &v.Scale); err != nil {
					return p, err
				}
			}
			p.columns[c.Name] = v
			switch strings.ToLower(c.DataType) {
			case "date", "datetime", "timestamp", "time", "double", "real", "longblob", "longtext", "mediumtext", "mediumblob", "json", "set", "enum", "geometry", "geometrycollection", "point", "linestring", "polygon", "multipoint", "multilinestring", "multipolygon":
				p.CheckValues = true
			}
		}
	}
	emptyChecked := false
	for _, c := range info.Columns {
		if p.columns[c.Name].ZeroLengthChar {
			if !emptyChecked {
				p.emptyTextRisk = CheckMySQLZeroLengthChar(ctx, w.db, "gbase8a", "VARCHAR(1)")
				emptyChecked = true
			}
			if p.emptyTextRisk != nil {
				if !appendExisting && c.Default != nil && *c.Default == "" {
					return p, fmt.Errorf("表 %s 列 %s 无法保留 DEFAULT '': %w", info.TableName, c.Name, p.emptyTextRisk)
				}
				// Reuse the normal value scan and the same guard during INSERT.
				p.CheckValues = true
			}
		}
		src := strings.ToUpper(strings.TrimSpace(c.DataType))
		integer := typemap.MySQLGBase8aIntegerType(src)
		if integer != "" {
			if strings.HasPrefix(src, "MEDIUMINT") {
				src = "MEDIUMINT"
			} else {
				src = integer // INTEGER and INT are aliases, regardless of display width.
			}
		}
		t := p.ColumnTypes[c.Name]
		dst, _, _ := strings.Cut(t, "(")
		if src == "TIMESTAMP" && dst == "TIMESTAMP" {
			warn(c.Name, fmt.Sprintf("列 %s 按 UTC 写入，GBase 8a 按原时间文本返回，查询 UNIX_TIMESTAMP 时请使用 UTC 会话", c.Name))
		}
		decl := strings.ToLower(c.DataType + " " + c.FormattedType)
		unsigned, zerofill := strings.Contains(decl, "unsigned"), strings.Contains(decl, "zerofill")
		if src != dst || unsigned || zerofill {
			label := c.FormattedType
			if label == "" || src == "ENUM" || src == "SET" {
				label = src
			}
			message := fmt.Sprintf("列 %s 从 %s 转为 %s", c.Name, label, t)
			if integer != "" && (unsigned || zerofill) {
				if src == dst {
					message = fmt.Sprintf("列 %s 使用 %s", c.Name, dst)
				}
				message += "，不保留 UNSIGNED 属性"
				if zerofill {
					message += "和 ZEROFILL 补零格式"
				}
			}
			switch src {
			case "JSON":
				message += "，保留 JSON 文本，不提供原生 JSON 校验"
			case "ENUM", "SET":
				message += "，保留标签文本，不保留取值约束"
			case "TIMESTAMP":
				message += "，按 UTC 保存，不自动转换时区"
			case "GEOMETRY", "GEOMETRYCOLLECTION", "POINT", "LINESTRING", "POLYGON", "MULTIPOINT", "MULTILINESTRING", "MULTIPOLYGON":
				message += "，保留含 SRID 的原始字节，不提供空间运算"
			}
			warn(c.Name, message)
		}
		if c.Generated != "" || strings.Contains(strings.ToLower(c.Extra), "virtual generated") || strings.Contains(strings.ToLower(c.Extra), "stored generated") {
			warn(c.Name, fmt.Sprintf("生成列 %s 仅保留当前值，后续写入不再自动计算", c.Name))
		}
	}
	w.mu.Lock()
	if w.plans == nil {
		w.plans = map[string]GBase8aTablePlan{}
	}
	w.plans[info.TableName] = p
	w.mu.Unlock()
	return p, nil
}

func (w *GBase8aWriter) gbase8aAutoTargetReason(info *source.TableDDLInfo, c source.ColumnInfo, dist GBase8aDistribution) string {
	if !w.autoSupported {
		return "无法确认目标允许会话级显式写入原 ID 并按步长 1 续号"
	}
	if typemap.MySQLGBase8aIntegerType(c.DataType) == "" {
		return "自增列类型无法无损保留为原生整数"
	}
	if c.IsNullable {
		return "可空列在目标可能触发自动编号"
	}
	for _, n := range dist.Columns {
		if strings.EqualFold(n, c.Name) {
			return "原生自增列不能作为 HASH 分布键"
		}
	}
	if info.Partition != nil {
		for _, key := range info.Partition.Keys {
			if strings.EqualFold(key.Column, c.Name) || key.Expression != "" {
				return "原生自增列不能作为分区键"
			}
		}
	}
	return ""
}

func (w *GBase8aWriter) gbase8aAutoReason(info *source.TableDDLInfo, c source.ColumnInfo, dist GBase8aDistribution, auto []GBase8aAutoRange) string {
	const unknownRange = "无法确认源自增范围和下一值"
	targetReason := w.gbase8aAutoTargetReason(info, c, dist)
	// A failed range lookup explains the missing values. Keep any independent
	// target restriction in the same warning, without a second generic reason.
	if len(auto) == 1 && auto[0].SourceErr != nil {
		reason := cmp.Or(strings.TrimSpace(auto[0].SourceErr.Error()), unknownRange)
		if targetReason != "" {
			reason += "。" + targetReason
		}
		return reason
	}
	if targetReason != "" {
		return targetReason
	}
	if len(auto) != 1 || auto[0].Next == "" {
		return unknownRange
	}
	// Explicit zero is replaced by a new ID even in NO_AUTO_VALUE_ON_ZERO
	// mode on 9.5.3.28. A higher source seed cannot be applied via ALTER.
	r := auto[0]
	if r.Min == "" && r.Max == "" && r.Next == "1" {
		return ""
	}
	low, e1 := strconv.ParseInt(r.Min, 10, 64)
	high, e2 := strconv.ParseInt(r.Max, 10, 64)
	next, e3 := strconv.ParseInt(r.Next, 10, 64)
	kind := typemap.MySQLGBase8aIntegerType(c.DataType)
	limit := typemap.GBase8aIntegerLimit(kind)
	if e1 != nil || e2 != nil || e3 != nil || low > high || low < -limit || high >= limit || next > limit {
		return fmt.Sprintf("原值或下一值超出 %s 自增范围，可用最大值为 %d", kind, limit)
	}
	if low <= 0 {
		return "含零或负数，目标可能改写原始 ID"
	}
	if next != high+1 {
		return "源自增下一值与目标续号规则不一致"
	}
	return ""
}

type gbase8aExistingColumn struct {
	name, decl string
	valueconv.GBase8aColumn
	required, hasDefault bool
	comment              string
	defaultValue         sql.NullString
	ordinal              int
}

func (w *GBase8aWriter) gbase8aColumns(ctx context.Context, table string) (map[string]gbase8aExistingColumn, error) {
	rows, err := w.db.QueryContext(ctx, `SELECT COLUMN_NAME, DATA_TYPE, COLUMN_TYPE, CHARACTER_MAXIMUM_LENGTH, NUMERIC_PRECISION, NUMERIC_SCALE,
		CHARACTER_SET_NAME, IS_NULLABLE, COLUMN_DEFAULT, EXTRA, COLUMN_COMMENT, ORDINAL_POSITION
		FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION`, w.schema, table)
	if err != nil {
		return nil, fmt.Errorf("读取 GBase 8a 目标列失败: %w", err)
	}
	defer rows.Close()
	cols := map[string]gbase8aExistingColumn{}
	for rows.Next() {
		var c gbase8aExistingColumn
		var length, precision, scale sql.NullInt64
		var charset, nullable, def, extra sql.NullString
		if err := rows.Scan(&c.name, &c.Kind, &c.decl, &length, &precision, &scale, &charset, &nullable, &def, &extra, &c.comment, &c.ordinal); err != nil {
			return nil, err
		}
		c.defaultValue = def
		c.Kind = strings.ToUpper(c.Kind)
		c.Length, c.Precision, c.Scale = length.Int64, precision.Int64, scale.Int64
		c.Auto = strings.Contains(strings.ToLower(extra.String), "auto_increment")
		c.Charset = strings.ToLower(charset.String)
		c.TimestampMicros = w.timestampMicros
		c.required, c.hasDefault = strings.EqualFold(nullable.String, "NO"), def.Valid
		c.TimestampNullToNow = c.Kind == "TIMESTAMP" && c.required
		cols[strings.ToLower(c.name)] = c
	}
	return cols, rows.Err()
}

func (w *GBase8aWriter) planGBase8aAppend(ctx context.Context, info *source.TableDDLInfo, p *GBase8aTablePlan, skip bool) error {
	cols, err := w.gbase8aColumns(ctx, info.TableName)
	if err != nil {
		return err
	}
	if len(cols) == 0 {
		return fmt.Errorf("仅数据迁移要求目标表 %s 已存在且可访问", info.TableName)
	}
	p.ColumnTypes = map[string]string{}
	p.CheckValues = true
	for _, c := range info.Columns {
		key := strings.ToLower(c.Name)
		actual, ok := cols[key]
		if !ok {
			return fmt.Errorf("目标表缺少可写列 %s", c.Name)
		}
		delete(cols, key)
		t, err := typemap.MySQLToGBase8a(c)
		if err != nil {
			return fmt.Errorf("列 %s: %w", c.Name, err)
		}
		// A pre-existing FLOAT can accept a checked subset of MySQL FLOAT.
		if strings.EqualFold(c.DataType, "float") {
			t = "FLOAT"
		}
		if !gbase8aCompatible(t, actual) {
			return fmt.Errorf("目标列 %s 类型 %s 与源类型 %s 不兼容", c.Name, actual.decl, c.DataType)
		}
		if actual.Auto {
			if !w.autoSupported {
				return fmt.Errorf("目标自增列 %s 无法显式写入原始 ID", c.Name)
			}
			p.NativeAuto = c.Name
		}
		if !skip && actual.required && c.IsNullable {
			return fmt.Errorf("源列 %s 可空，但目标列为 NOT NULL", c.Name)
		}
		actual.ZeroLengthChar = source.IsMySQLZeroLengthChar(c)
		p.columns[c.Name] = actual.GBase8aColumn
		p.ColumnTypes[c.Name] = strings.ToUpper(actual.decl)
	}
	if !skip {
		for _, c := range cols {
			if c.required && !c.hasDefault && !c.Auto {
				return fmt.Errorf("目标额外列 %s 为 NOT NULL 且无默认值", c.name)
			}
		}
	}
	return w.CheckGBase8aTriggers(ctx, info.TableName)
}

func (w *GBase8aWriter) CheckGBase8aTriggers(ctx context.Context, table string) error {
	var triggers int
	if err := w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.TRIGGERS WHERE EVENT_OBJECT_SCHEMA = ? AND EVENT_OBJECT_TABLE = ?`, w.schema, table).Scan(&triggers); err != nil {
		return fmt.Errorf("读取 GBase 8a 目标业务触发器: %w", err)
	}
	if triggers > 0 {
		return fmt.Errorf("目标表 %s 存在业务触发器，无法安全重建或追加", table)
	}
	return nil
}

func gbase8aCompatible(mapped string, target gbase8aExistingColumn) bool {
	kind, _, _ := strings.Cut(mapped, "(")
	switch kind {
	case "VARCHAR", "LONGTEXT", "TEXT":
		if target.Charset != "utf8" && target.Charset != "utf8mb3" && target.Charset != "utf8mb4" {
			return false
		}
		switch target.Kind {
		case "CHAR", "VARCHAR", "TEXT", "LONGTEXT":
			return true
		}
	case "BLOB", "LONGBLOB":
		switch target.Kind {
		case "BINARY", "VARBINARY", "BLOB", "LONGBLOB":
			return true
		}
	case "TINYINT", "SMALLINT", "INT", "BIGINT", "DECIMAL":
		switch target.Kind {
		case "TINYINT", "SMALLINT", "INT", "BIGINT", "DECIMAL":
			return true
		}
	case "DATETIME":
		return target.Kind == "DATETIME" || target.Kind == "TIMESTAMP"
	case "FLOAT", "DOUBLE":
		// A fixed number of fractional places would silently round.
		return !strings.Contains(target.decl, ",") && (target.Kind == kind || target.Kind == "DOUBLE")
	default:
		return kind == target.Kind
	}
	return false
}
