package partition

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
	"dbgold/datamigrate/typemap"
)

type xuguPartitionKey struct {
	name, kind, function string
	integerBits          int
}

func (c *compiler) xuguKeys(src *source.PartitionSpec, method string) ([]xuguPartitionKey, error) {
	if len(src.Keys) == 0 {
		return nil, fmt.Errorf("虚谷分区缺少键列")
	}
	var keys []xuguPartitionKey
	for _, key := range src.Keys {
		name, fn := key.Column, ""
		if name == "" {
			if source.IsPGFamily(c.opt.SourceType) {
				return nil, fmt.Errorf("PG 表达式分区键 %q 无法证明与虚谷等价", key.Expression)
			}
			t, err := sqlsyntax.Lex(key.Expression)
			if method != "RANGE" || err != nil || len(t) != 4 || (!t[0].Is("YEAR") && !t[0].Is("TO_DAYS")) || !t[1].Is("(") || (t[2].Kind != 'i' && t[2].Kind != 'q') || !t[3].Is(")") {
				return nil, fmt.Errorf("虚谷 %s 分区表达式 %q 无法证明逐行归属", method, key.Expression)
			}
			fn = strings.ToUpper(t[0].Text)
			name = t[2].Text
			if t[2].Kind == 'q' {
				name = t[2].Value
			}
		}
		col, ok := c.column(name)
		if !ok {
			return nil, fmt.Errorf("分区键 %q 不在源表列中", name)
		}
		kind := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(col.DataType)), " unsigned")
		var targetType string
		var err error
		if source.IsPGFamily(c.opt.SourceType) {
			targetType, err = typemap.PGToXugu(col)
			switch strings.ToUpper(targetType) {
			case "SMALLINT", "INT", "INTEGER", "BIGINT":
				kind = "integer"
			case "DATE":
				kind = "date"
			default:
				return nil, fmt.Errorf("PG 分区键 %s 的类型 %s 与虚谷路由尚未验证", name, col.FormattedType)
			}
		} else {
			targetType, err = typemap.MySQLToXugu(col)
		}
		if err != nil {
			return nil, err
		}
		var bits int
		switch kind {
		case "tinyint", "smallint", "mediumint", "integer", "int", "bigint":
			bits = map[string]int{"TINYINT": 8, "SMALLINT": 16, "INT": 32, "INTEGER": 32, "BIGINT": 64}[targetType]
			if bits == 0 {
				return nil, fmt.Errorf("分区键 %s 的目标数值范围未知", name)
			}
			kind = "integer"
		case "date", "datetime":
		default:
			if method != "HASH" {
				return nil, fmt.Errorf("列 %s 的 %s 排序或等值比较不能证明与虚谷分区等价", name, col.DataType)
			}
			// LOB, JSON and user types are not native scalar hash keys.
			switch kind {
			case "char", "varchar", "binary", "varbinary", "dec", "fixed", "decimal", "numeric", "bit", "time", "timestamp":
			default:
				return nil, fmt.Errorf("列 %s 的类型 %s 未验证为虚谷 HASH 键", name, col.DataType)
			}
		}
		if fn != "" && kind != "date" && kind != "datetime" {
			return nil, fmt.Errorf("%s 分区函数只支持 DATE 或 DATETIME 列", fn)
		}
		if method != "HASH" && col.IsNullable {
			return nil, fmt.Errorf("可空 %s 分区键 %s 的 NULL 归属无法证明与虚谷相同", method, name)
		}
		mapped := c.opt.ColumnName(name)
		if err := c.validateName(mapped); err != nil {
			return nil, err
		}
		domain := KeyColumnDomain{Column: mapped, DataType: targetType, Nullable: col.IsNullable}
		if !slices.Contains(c.keyColumns, domain) {
			c.keyColumns = append(c.keyColumns, domain)
		}
		keys = append(keys, xuguPartitionKey{name: mapped, kind: kind, function: fn, integerBits: bits})
	}
	return keys, nil
}

func xuguBoundary(v source.PartitionValue, key xuguPartitionKey) (source.PartitionValue, error) {
	if v.Kind == "minvalue" || v.Kind == "maxvalue" {
		return v, nil
	}
	if key.function != "" {
		n, err := strconv.Atoi(v.Text)
		if v.Kind != "number" || err != nil {
			return v, fmt.Errorf("函数 %s 需要整数分区边界", key.function)
		}
		var d time.Time
		if key.function == "YEAR" {
			if n < 1000 || n > 9999 {
				return v, fmt.Errorf("YEAR 分区边界 %d 超出日期范围", n)
			}
			d = time.Date(n, 1, 1, 0, 0, 0, 0, time.UTC)
		} else {
			// MySQL TO_DAYS('1970-01-01') = 719528. Work in calendar days;
			// nanosecond durations would overflow on wide year ranges.
			if n < 365243 || n > 3652424 {
				return v, fmt.Errorf("TO_DAYS 分区边界 %d 超出有效日期范围", n)
			}
			d = time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, n-719528)

		}
		v = source.PartitionValue{Kind: "string", Text: d.Format("2006-01-02")}
	}
	if key.kind == "integer" {
		if v.Kind != "number" {
			return v, fmt.Errorf("整数分区键出现非数字边界 %q", v.Text)
		}
		if _, err := strconv.ParseInt(v.Text, 10, key.integerBits); err != nil {
			return v, fmt.Errorf("分区边界 %q 超出虚谷 %d 位有符号整数范围", v.Text, key.integerBits)
		}
		return canonicalValue(v)
	}
	if v.Kind != "string" && v.Kind != "date" && v.Kind != "timestamp" {
		return v, fmt.Errorf("日期键缺少原生日期常量 %q", v.Text)
	}
	return source.XuguTemporalPartitionValue(key.kind, v.Text)
}

func (c *compiler) prepareXugu(dst, src *source.PartitionSpec, mapping *[]Mapping) error {
	if source.IsPGFamily(c.opt.SourceType) {
		if src.RowMovement != "enabled" || len(src.Keys) != 1 || len(src.Partitions) == 0 {
			return fmt.Errorf("PG 到虚谷需要单列分区键、非空分区清单及等价的跨分区行移动能力")
		}
		for _, part := range src.Partitions {
			if part.Subpartition != nil {
				return fmt.Errorf("PG 多级分区尚无法保留虚谷物理叶映射")
			}
		}
		if src.Method == "RANGE" {
			// PG catalogs enumerate children by OID. Xugu's first lower bound is
			// implicit and subsequent lower bounds come from the previous leaf.
			sorted, err := orderedPGXuguRanges(src)
			if err != nil {
				return err
			}
			src = sorted
			*dst = *source.ClonePartitionSpec(sorted)
		}
	} else if c.opt.SourceType != "mysql" || c.opt.TargetType != "xugu" {
		return fmt.Errorf("虚谷不支持 %s 分区源", c.opt.SourceType)
	}
	var template string
	return c.xuguLevel(dst, src, "", &template, mapping)
}

func orderedPGXuguRanges(src *source.PartitionSpec) (*source.PartitionSpec, error) {
	byLower := make(map[source.PartitionValue]source.Partition, len(src.Partitions))
	for _, part := range src.Partitions {
		if part.Default || len(part.Lower) != 1 || len(part.Upper) != 1 {
			return nil, fmt.Errorf("PG RANGE 分区 %s 缺少可转换的单列范围", part.Name)
		}
		lower, err := canonicalValue(part.Lower[0])
		if err != nil {
			return nil, err
		}
		byLower[lower] = part
	}
	sorted := *src
	sorted.Partitions = make([]source.Partition, 0, len(src.Partitions))
	next := source.PartitionValue{Kind: "minvalue"}
	for len(sorted.Partitions) < len(src.Partitions) {
		part, found := byLower[next]
		if !found {
			return nil, fmt.Errorf("PG RANGE 分区不是从 MINVALUE 开始的连续区间")
		}
		delete(byLower, next)
		part.Ordinal = len(sorted.Partitions) + 1
		sorted.Partitions = append(sorted.Partitions, part)
		var err error
		next, err = canonicalValue(part.Upper[0])
		if err != nil {
			return nil, err
		}
	}
	return &sorted, nil
}

func IsXuguNativePlan(plan *Plan) bool {
	return plan != nil && (strings.HasPrefix(plan.Rule, "mysql-xugu-native-partitions") || strings.HasPrefix(plan.Rule, "pg-xugu-native-partitions"))
}

func (c *compiler) xuguLevel(dst, src *source.PartitionSpec, parent string, template *string, mapping *[]Mapping) error {
	if src.Unsupported != "" || src.Interval != nil || src.Automatic != "" || len(src.Partitions) == 0 {
		return fmt.Errorf("分区清单为空、自动拓展或源目录未完整解析: %s", src.Unsupported)
	}
	m := baseMethod(src.Method)
	if m == "KEY" {
		m = "HASH"
	}
	switch m {
	case "RANGE", "LIST":
		if parent != "" {
			return fmt.Errorf("MySQL 二级分区必须是 HASH 或 KEY")
		}
	case "HASH":
		if len(src.Partitions) != 1 {
			return fmt.Errorf("%s %s 的 %d 个桶与虚谷 HASH 散列算法不保证逐行归属相同", c.opt.SourceType, src.Method, len(src.Partitions))
		}
		if p := src.Partitions[0]; p.HashModulus != 1 || p.HashRemainder != 0 {
			return fmt.Errorf("%s 单桶目录缺少有效模数/余数", src.Method)
		}
		if src.Algorithm == "" || src.Algorithm == "mysql-key-unresolved" {
			return fmt.Errorf("%s 缺少原生散列身份或解析后的键列", src.Method)
		}
		dst.Algorithm = "xugu-native-hash"
	default:
		return fmt.Errorf("虚谷未验证的分区方法 %q", src.Method)
	}
	keys, err := c.xuguKeys(src, m)
	if err != nil {
		return err
	}
	dst.Method, dst.RowMovement = m, "enabled"
	dst.Keys = nil
	for _, k := range keys {
		dst.Keys = append(dst.Keys, source.PartitionKey{Column: k.name})
		if k.function != "" {
			c.rules = append(c.rules, strings.ToLower(k.function)+"-to-date-boundary")
		}
	}
	nested := src.Partitions[0].Subpartition != nil
	if nested && (m == "HASH" || parent != "") {
		return fmt.Errorf("虚谷 HASH 一级分区或二级叶不能再定义子分区")
	}
	for i, p := range src.Partitions {
		if p.Ordinal != i+1 || (p.Subpartition != nil) != nested {
			return fmt.Errorf("源分区顺序或各父分区的子模板不一致")
		}
		d := &dst.Partitions[i]
		d.Schema, d.Name = c.opt.TargetSchema, c.opt.Name(p.Name)
		if err := c.validateName(d.Name); err != nil {
			return err
		}
		if parent == "" {
			if c.names[strings.ToLower(d.Name)] {
				return fmt.Errorf("目标虚谷分区名 %q 冲突", d.Name)
			}
			c.names[strings.ToLower(d.Name)] = true
		} else {
			if *template == "" {
				*template = d.Name
			}
			d.XuguTemplateName, d.Name = *template, parent
		}
		if err := validateValues(p, m, len(keys)); err != nil {
			return fmt.Errorf("分区 %s: %w", p.Name, err)
		}
		switch m {
		case "RANGE":
			if p.Default || !p.LowerInclusive || p.UpperInclusive || (i == 0 && !allKind(p.Lower, "minvalue")) || (i > 0 && !sameValues(p.Lower, src.Partitions[i-1].Upper)) {
				return fmt.Errorf("分区 %s 不能表示为连续左闭右开的虚谷 RANGE", p.Name)
			}
			for _, vs := range [][]source.PartitionValue{d.Lower, d.Upper} {
				for k, v := range vs {
					if (v.Kind == "maxvalue" || v.Kind == "minvalue") && !allKind(vs, v.Kind) {
						return fmt.Errorf("分区 %s 的混合无穷元组不能表示为虚谷 MAXVALUES", p.Name)
					}
					vs[k], err = xuguBoundary(v, keys[k])
					if err != nil {
						return err
					}
				}
			}
			if allKind(d.Upper, "minvalue") || (allKind(d.Upper, "maxvalue") && i != len(src.Partitions)-1) {
				return fmt.Errorf("分区 %s 的无穷上界位置无效", p.Name)
			}
		case "LIST":
			if !p.Default {
				if len(p.Values) != 1 {
					return fmt.Errorf("LIST 分区 %s 包含 %d 个值组，虚谷每个命名分区只接受一个键元组，不能保留分组", p.Name, len(p.Values))
				}
				for k, v := range p.Values[0] {
					if v.Kind == "minvalue" || v.Kind == "maxvalue" {
						return fmt.Errorf("LIST 分区 %s 含无穷边界", p.Name)
					}
					d.Values[0][k], err = xuguBoundary(v, keys[k])
					if err != nil {
						return err
					}
				}
			}
		}
		if nested {
			if err := c.xuguLevel(d.Subpartition, p.Subpartition, d.Name, template, mapping); err != nil {
				return fmt.Errorf("分区 %s 的子模板: %w", p.Name, err)
			}
			if i > 0 && (!slices.Equal(dst.Partitions[0].Subpartition.Keys, d.Subpartition.Keys) || src.Partitions[0].Subpartition.Method != p.Subpartition.Method) {
				return fmt.Errorf("各父分区的二级键或方法不一致，虚谷需要统一模板")
			}
		} else {
			*mapping = append(*mapping, Mapping{SourceSchema: p.Schema, SourceName: p.Name, TargetSchema: d.Schema, TargetName: d.Name})
		}
	}
	source.OrderXuguListPartitions(dst)
	return nil
}

func (c *compiler) xuguClause(s *source.PartitionSpec, sub bool) (string, error) {
	prefix := "PARTITION"
	if sub {
		prefix = "SUBPARTITION"
	}
	var entries []string
	for _, p := range s.Partitions {
		name := p.Name
		if sub {
			name = p.XuguTemplateName
		}
		entry := c.quote(name)
		switch s.Method {
		case "RANGE":
			val := "MAXVALUES"
			if !allKind(p.Upper, "maxvalue") {
				var e error
				val, e = c.tuple(p.Upper)
				if e != nil {
					return "", e
				}
			}
			entry += " VALUES LESS THAN (" + val + ")"
		case "LIST":
			val := "OTHERVALUES"
			if !p.Default {
				var e error
				val, e = c.tuple(p.Values[0])
				if e != nil {
					return "", e
				}
			}
			entry += " VALUES (" + val + ")"
		}
		entries = append(entries, entry)
	}
	clause := prefix + " BY " + s.Method + " (" + c.keys(s) + ") " + prefix + "S (" + strings.Join(entries, ", ") + ")"
	if child := s.Partitions[0].Subpartition; child != nil {
		childSQL, err := c.xuguClause(child, true)
		if err != nil {
			return "", err
		}
		clause += " " + childSQL
	}
	return clause, nil
}
