package partition

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
)

// CompileGBase8a verifies native insert routing on 9.5.3.28. Its RANGE/LIST
// grammar accepts one integer key, not MySQL's COLUMNS syntax. The cluster
// folds partition names independently of the table/column naming preference.
func CompileGBase8a(info *source.TableDDLInfo, lowerCase bool) (*Plan, string, error) {
	return CompileGBase8aForTarget(info, lowerCase, nil)
}

// CompileGBase8aForTarget validates an append against the existing key type.
// A nil types map uses the CREATE mapping for a new table.
func CompileGBase8aForTarget(info *source.TableDDLInfo, lowerCase bool, types map[string]string) (*Plan, string, error) {
	return CompileGBase8aSource("mysql", info, lowerCase, types)
}

// CompileGBase8aSource receives columns in transfer types, but routing and
// nullability must be proved against the original source product.
func CompileGBase8aSource(product string, info *source.TableDDLInfo, lowerCase bool, types map[string]string) (*Plan, string, error) {
	if product != "mysql" && product != "oracle" && product != "postgres" {
		return nil, "", fmt.Errorf("不支持的 GBase 8a 分区来源 %s", product)
	}
	if info == nil || info.Partition == nil {
		return nil, "", fmt.Errorf("缺少源分区元数据")
	}
	s := info.Partition
	if s.Unsupported != "" {
		return nil, "", fmt.Errorf("无法确认源分区定义: %s", s.Unsupported)
	}
	switch method(s.Method) {
	case "RANGE", "RANGE COLUMNS", "LIST", "LIST COLUMNS":
	default:
		return nil, "", fmt.Errorf("%s 分区无法证明在 GBase 8a 上路由等价", s.Method)
	}
	if len(s.Keys) != 1 || s.Keys[0].Column == "" || s.Keys[0].Expression != "" {
		return nil, "", fmt.Errorf("GBase 8a 仅支持可核验的单个整数列分区，无法保留表达式或复合分区键")
	}
	if len(s.Partitions) > 8192 || s.Automatic != "" || s.Interval != nil {
		return nil, "", fmt.Errorf("GBase 8a 不能保留动态分区或超过 8192 个分区的表")
	}
	columnName := func(s string) string { return s }
	if lowerCase {
		columnName = strings.ToLower
	}
	c := compiler{
		info:    info,
		opt:     Options{SourceType: product, TargetType: "gbase8a", Name: strings.ToLower, ColumnName: columnName},
		profile: Profile{Product: "gbase8a", Version: "9.5.3.28", Features: map[string]bool{FeatureRange: true, FeatureList: true}},
		names:   map[string]bool{}, leafKeys: map[string]bool{},
	}
	key := s.Keys[0]
	col, ok := c.column(key.Column)
	if !ok {
		return nil, "", fmt.Errorf("分区列 %s 不在源表中", key.Column)
	}
	kind, err := typemap.MySQLToGBase8a(col)
	if err != nil || typemap.GBase8aIntegerLimit(kind) == 0 {
		return nil, "", fmt.Errorf("分区列 %s 的 %s 类型不能按 GBase 8a 整数分区路由无损保留", key.Column, col.DataType)
	}
	if product == "oracle" && s.RowMovement != "disabled" {
		return nil, "", fmt.Errorf("不能保留 Oracle 分区键的行移动语义")
	}
	if types != nil {
		original := kind
		decl := types[columnName(col.Name)]
		kind, _, _ = strings.Cut(strings.ToUpper(strings.TrimSpace(decl)), "(")
		if product != "mysql" && typemap.GBase8aIntegerLimit(kind) < typemap.GBase8aIntegerLimit(original) {
			return nil, "", fmt.Errorf("目标分区键 %s 的类型 %q 无法保留源整数范围", key.Column, decl)
		}
		if typemap.GBase8aIntegerLimit(kind) == 0 {
			return nil, "", fmt.Errorf("目标分区列 %s 的类型 %q 无法确认整数分区路由", key.Column, decl)
		}
	}
	routing := source.ClonePartitionSpec(s)
	if product == "postgres" && method(s.Method) == "RANGE" {
		if err := orderGBase8aRanges(routing.Partitions); err != nil {
			return nil, "", err
		}
	}
	if err := checkGBase8aBoundaries(routing, kind); err != nil {
		return nil, "", err
	}
	p := &Plan{Source: source.ClonePartitionSpec(s), Target: source.ClonePartitionSpec(routing), Rule: product + "-gbase8a-integer-" + strings.ToLower(baseMethod(s.Method))}
	// 8a does not permit UPDATE of the partition key. Preserve this difference
	// in the report (the caller also emits a warning), never as a false claim
	// of identical cross-partition UPDATE support.
	routing.RowMovement, p.Target.RowMovement = "disabled", "disabled"
	p.Target.SourceDDL = ""
	if err := c.prepare(p.Target, routing, 0, &p.Mapping); err != nil {
		return nil, "", err
	}
	p.Target.Keys[0].DataType = kind
	clause, err := c.inlineFlat(p.Target)
	if err != nil {
		return nil, "", err
	}
	return p, "\n" + clause, nil
}

// Reject non-integral constants before constructing any target SQL. This also
// guards against ambiguous or partially read catalogs before an overwrite.
func checkGBase8aBoundaries(s *source.PartitionSpec, kind string) error {
	limit := typemap.GBase8aIntegerLimit(kind)
	number := func(v source.PartitionValue, name string) (int64, error) {
		n, err := strconv.ParseInt(v.Text, 10, 64)
		if v.Kind != "number" || err != nil || n < -limit || n > limit {
			return 0, fmt.Errorf("分区 %s 的边界 %q 无法用目标 %s 表示", name, v.Text, kind)
		}
		return n, nil
	}
	seen := map[string]bool{}
	var prev int64
	for i, p := range s.Partitions {
		if p.Ordinal != i+1 || p.Default || p.Subpartition != nil || p.IsInterval {
			return fmt.Errorf("无法等价保留分区 %s 的顺序、默认分区、间隔或子分区", p.Name)
		}
		if baseMethod(s.Method) == "RANGE" {
			if len(p.Upper) != 1 || len(p.Lower) != 1 || len(p.Values) != 0 {
				return fmt.Errorf("RANGE 分区 %s 边界不完整", p.Name)
			}
			v := p.Upper[0]
			if v.Kind == "maxvalue" && i == len(s.Partitions)-1 {
				continue
			}
			n, err := number(v, p.Name)
			if err != nil {
				return err
			}
			if i > 0 && n <= prev {
				return fmt.Errorf("RANGE 分区 %s 需要严格递增的整数上界或末尾 MAXVALUE", p.Name)
			}
			prev = n
			continue
		}
		for _, vs := range p.Values {
			if len(vs) != 1 {
				return fmt.Errorf("LIST 分区 %s 的边界不是单值", p.Name)
			}
			value := "NULL"
			if vs[0].Kind != "null" {
				n, err := number(vs[0], p.Name)
				if err != nil {
					return err
				}
				value = strconv.FormatInt(n, 10)
			}
			if seen[value] {
				return fmt.Errorf("LIST 分区 %s 的值 %s 重复", p.Name, value)
			}
			seen[value] = true
		}
	}
	return nil
}

// pg_inherits order follows creation, not interval order. Sort only the target
// copy so the original leaf identities remain available for source rechecks.
func orderGBase8aRanges(parts []source.Partition) error {
	upper := map[string]int64{}
	for _, p := range parts {
		if p.Default || len(p.Upper) != 1 || len(p.Lower) != 1 {
			return fmt.Errorf("分区 %s 没有完整的整数范围", p.Name)
		}
		v := p.Upper[0]
		if v.Kind == "maxvalue" {
			continue
		}
		n, err := strconv.ParseInt(v.Text, 10, 64)
		if v.Kind != "number" || err != nil {
			return fmt.Errorf("分区 %s 不是可核对的整数范围", p.Name)
		}
		upper[LeafKey(p.Schema, p.Name)] = n
	}
	slices.SortFunc(parts, func(a, b source.Partition) int {
		x, xFinite := upper[LeafKey(a.Schema, a.Name)]
		y, yFinite := upper[LeafKey(b.Schema, b.Name)]
		if xFinite != yFinite {
			if xFinite {
				return -1
			}
			return 1
		}
		return cmp.Compare(x, y)
	})
	for i := range parts {
		parts[i].Ordinal = i + 1
	}
	return nil
}
