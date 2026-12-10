package datamigrate

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"
)

func (m *Migrator) loadPGXuguSnapshot(ctx context.Context, tables, views []string) (*source.PGSnapshot, error) {
	r, ok := pgXuguOriginalReader(m.reader).(interface {
		ReadPGXuguSnapshot(context.Context, []string, []string) (*source.PGSnapshot, error)
	})
	if !ok {
		return nil, fmt.Errorf("PG 源缺少按迁移范围读取元数据的能力")
	}
	snap, err := r.ReadPGXuguSnapshot(ctx, tables, views)
	if err != nil {
		return nil, err
	}
	if snap == nil {
		return nil, fmt.Errorf("PG 源元数据为空")
	}
	for i := range snap.Tables {
		t := &snap.Tables[i]
		for j := range t.Indexes {
			idx := &t.Indexes[j]
			preparePGXuguIndex(idx, snap.Profile.Product == "kingbase")
		}
		for j := range t.ForeignKeys {
			fk := &t.ForeignKeys[j]
			switch {
			case fk.Unsupported != "":
			case fk.RefSchema != "" && fk.RefSchema != snap.Profile.Schema:
				fk.Unsupported = "跨 Schema 外键的目标表映射未经验证"
			case fk.PG != nil && (fk.PG.Deferrable || fk.PG.InitiallyDeferred || !fk.PG.Validated || fk.PG.Match != "" && fk.PG.Match != "s"):
				fk.Unsupported = "延迟、未验证或非 MATCH SIMPLE 的 PG 外键无法等价转换"
			case fk.PG != nil && pgXuguFKSubset(fk.PG.Definition):
				fk.Unsupported = "按特定列 SET NULL/DEFAULT 的 PG 外键无法等价转换"
			}
		}
	}
	return snap, nil
}

func pgXuguOriginalReader(r source.Reader) source.Reader {
	if w, ok := r.(interface{ UnderlyingReader() source.Reader }); ok {
		return w.UnderlyingReader()
	}
	return r
}

func pgXuguFKSubset(ddl string) bool {
	tokens, err := sqlsyntax.Lex(ddl)
	if err != nil {
		return true
	}
	for i := 0; i+2 < len(tokens); i++ {
		if tokens[i].Is("SET") && (tokens[i+1].Is("NULL") || tokens[i+1].Is("DEFAULT")) && tokens[i+2].Is("(") {
			return true
		}
	}
	return false
}

func preparePGXuguIndex(idx *source.IndexInfo, preserveCase bool) {
	idx.PGXuguNullFilteredUnique = false
	if idx.Unsupported != "" {
		return
	}
	p := idx.PG
	if p != nil && p.Predicate != "" && idx.IsUnique && !idx.IsPrimary && len(idx.Columns) > 0 && p.ConstraintType == "" && p.ConstraintName == "" {
		// Full UNIQUE admits repeated NULL-containing keys in Xugu. Dropping
		// this predicate changes index coverage, but preserves uniqueness.
		tokens, err := sqlsyntax.Lex(p.Predicate)
		idx.PGXuguNullFilteredUnique = err == nil && sqlsyntax.ColumnIsNotNull(tokens, idx.Columns[0], preserveCase)
	}
	idx.Unsupported = pgXuguIndexReason(*idx)
	if idx.Unsupported != "" {
		idx.PGXuguNullFilteredUnique = false
	}
}

func pgXuguIndexReason(idx source.IndexInfo) string {
	p := idx.PG
	if p == nil {
		return ""
	}
	switch {
	case !p.Valid || !p.Immediate || p.Deferrable || p.InitiallyDeferred:
		return "无效索引或可延迟唯一约束无法等价转换"
	case p.NullsNotDistinct:
		return "NULLS NOT DISTINCT 唯一约束无法等价转换"
	case p.Expressions != "" || p.Predicate != "" && !idx.PGXuguNullFilteredUnique || p.KeyCount != len(idx.Columns):
		return "表达式、部分或 INCLUDE 索引无法等价转换"
	case p.NonDefaultOpClass || p.NonDefaultCollation || !strings.EqualFold(idx.Method, "btree"):
		return "非默认操作符类、排序规则或非 BTREE 索引无法等价转换"
	case p.ConstraintType != "" && !p.Validated:
		return "未验证的源约束无法等价转换"
	}
	for _, option := range p.Options {
		if option < 0 || option & ^3 != 0 {
			return "源索引含未知排序标志"
		}
		if option == 1 || option == 2 {
			return "PG 索引指定了非默认 NULL 排序，无法用虚谷普通索引保留"
		}
	}
	return ""
}

func (m *Migrator) preparePGXuguSourceTable(ctx context.Context, t *source.PGTable) ([]string, error) {
	for _, o := range t.Unsupported {
		if o.Kind == "metadata" || o.Kind == "table" || m.cfg.Content != "data_only" {
			return nil, pgXuguSourceError(fmt.Errorf("%s %s: %s", o.Kind, o.Name, o.Reason), o.Definition)
		}
	}
	if len(t.Info.Columns) == 0 {
		return nil, fmt.Errorf("源表缺少列元数据")
	}
	if t.PartitionChild || t.Inherits && t.Info.Partition == nil {
		return nil, fmt.Errorf("请选择分区根表，传统 PG 继承表无法等价迁移")
	}

	appendOnly := m.cfg.Content == "data_only"
	var warnings []string
	var inferred []int
	identityCount := 0
	for i, c := range t.Info.Columns {
		if c.Generated != "" && c.Generated != "0" {
			return nil, pgXuguColumnExpressionError(c, fmt.Errorf("列 %s 的 PG 生成表达式无法等价迁移", c.Name))
		}
		kind := typemap.PGOracleBaseType(c.DataType)
		if c.Extra == "auto_increment" || c.Identity != "" && c.Identity != "0" {
			if kind != "int2" && kind != "int4" && kind != "int8" {
				return nil, pgXuguColumnExpressionError(c, fmt.Errorf("列 %s 的类型 %s 不能映射虚谷 IDENTITY", c.Name, c.DataType))
			}
			identityCount++
		}
		if kind == "numeric" && (appendOnly || c.Precision < 1 || c.Precision > 38 || c.Scale < 0 || c.Scale > c.Precision) {
			if c.TypeKind != "" && c.TypeKind != "b" || c.TypeSchema != "" && c.TypeSchema != "pg_catalog" && c.TypeSchema != "sys_catalog" {
				return nil, fmt.Errorf("列 %s 含用户定义的 NUMERIC 域", c.Name)
			}
			inferred = append(inferred, i)
			continue
		}
		if _, err := typemap.PGToXugu(c); err != nil {
			return nil, fmt.Errorf("列 %s: %w", c.Name, err)
		}
	}
	if identityCount > 1 {
		return nil, fmt.Errorf("虚谷每张表只允许一个 IDENTITY 列")
	}
	if identityCount > 0 {
		notes, err := m.preparePGXuguIdentity(ctx, t)
		if err != nil {
			return nil, err
		}
		warnings = append(warnings, notes...)
	}
	if len(inferred) > 0 {
		if err := m.preparePGXuguNumbers(ctx, t, inferred, appendOnly); err != nil {
			return nil, err
		}
	}
	return warnings, nil
}

func (m *Migrator) preparePGXuguIdentity(ctx context.Context, t *source.PGTable) ([]string, error) {
	var notes []string
	for i := range t.Info.Columns {
		c := &t.Info.Columns[i]
		if c.Extra != "auto_increment" && (c.Identity == "" || c.Identity == "0") {
			continue
		}
		var seq *source.PGSequence
		for j := range t.Sequences {
			s := &t.Sequences[j]
			if s.ColumnName != c.Name {
				continue
			}
			if seq != nil {
				return nil, fmt.Errorf("列 %s 引用多个源序列", c.Name)
			}
			seq = s
		}
		if seq == nil {
			return nil, fmt.Errorf("列 %s 缺少源序列状态", c.Name)
		}
		if seq.Unsupported != "" {
			return nil, fmt.Errorf("列 %s 序列 %s: %s", c.Name, seq.Name, seq.Unsupported)
		}
		if seq.Shared || len(seq.Bindings) != 1 {
			return nil, fmt.Errorf("列 %s 的序列 %s 由多个对象共享或缺少可验证的列绑定", c.Name, seq.Name)
		}
		if seq.Cycle || seq.Exhausted || seq.Increment <= 0 || seq.StartValue <= 0 {
			return nil, fmt.Errorf("列 %s 序列 %s 已耗尽、循环或缺少可表示的正续号和步长", c.Name, seq.Name)
		}
		if seq.Cache > 1 && seq.IsCalled {
			return nil, fmt.Errorf("列 %s 的序列 %s 启用 CACHE %d，目录高水位不能证明各会话的下一值", c.Name, seq.Name, seq.Cache)
		}
		unique, err := pgXuguIdentityKey(c, t.Indexes, m.cfg.Content != "data_only")
		if err != nil {
			return nil, err
		}
		var typeMax int64
		switch typemap.PGOracleBaseType(c.DataType) {
		case "int2":
			typeMax = math.MaxInt16
		case "int4":
			typeMax = math.MaxInt32
		case "int8":
			typeMax = math.MaxInt64
		default:
			return nil, fmt.Errorf("列 %s 的类型 %s 不能映射虚谷 IDENTITY", c.Name, c.DataType)
		}
		if seq.Max < typeMax {
			return nil, fmt.Errorf("列 %s 的源序列 %s 指定 MAXVALUE %d，虚谷 IDENTITY 无法在该上限停止生成", c.Name, seq.Name, seq.Max)
		}
		if seq.Increment > typeMax {
			return nil, fmt.Errorf("列 %s 的序列步长超出目标整数范围", c.Name)
		}
		r, ok := pgXuguOriginalReader(m.reader).(interface {
			PGXuguIdentityData(context.Context, string, string, bool, bool) (*int64, bool, bool, error)
		})
		if !ok {
			return nil, fmt.Errorf("源库无法验证 %s 的 IDENTITY 历史数据", c.Name)
		}
		tighten := m.cfg.Content != "data_only"
		maximum, dups, nulls, err := r.PGXuguIdentityData(ctx, t.Info.TableName, c.Name, tighten && !unique, tighten && c.IsNullable)
		if err != nil {
			return nil, err
		}
		if dups || nulls {
			return nil, fmt.Errorf("列 %s 含重复值或 NULL，无法建立虚谷 IDENTITY", c.Name)
		}
		seed, err := pgXuguNextIdentity(seq.StartValue, seq.Increment, min(typeMax, seq.Max), maximum)
		if err != nil {
			return nil, fmt.Errorf("列 %s: %w", c.Name, err)
		}
		if seed != seq.StartValue {
			notes = append(notes, fmt.Sprintf("列 %s 依据已存在的 ID 将下一值从 %d 调整至 %d，保留步长 %d", c.Name, seq.StartValue, seed, seq.Increment))
		}
		if tighten && (!unique || c.IsNullable) {
			notes = append(notes, fmt.Sprintf("列 %s 的历史数据通过唯一性和非空检查，虚谷 IDENTITY 将强制唯一、非空", c.Name))
		}
		c.XuguIdentityNext, c.XuguIdentityIncrement = strconv.FormatInt(seed, 10), seq.Increment
		c.XuguIdentityUnique, c.Extra = unique || tighten, "auto_increment"
		if tighten {
			c.IsNullable = false
			if c.Identity == "a" {
				notes = append(notes, fmt.Sprintf("列 %s 的 PG GENERATED ALWAYS 在虚谷以可显式写入的 IDENTITY 生成值，请核对应用写入权限", c.Name))
			}
		}
	}
	return notes, nil
}

func pgXuguColumnExpressionError(c source.ColumnInfo, err error) error {
	if c.Default == nil {
		return err
	}
	return pgXuguSourceError(err, *c.Default)
}

// A target identity owns one index. Multiple distinct source names cannot be
// represented by that single object. Append jobs do not create index names.
func pgXuguIdentityKey(c *source.ColumnInfo, indexes []source.IndexInfo, create bool) (bool, error) {
	unique := false
	for _, idx := range indexes {
		if !idx.IsPrimary && !idx.IsUnique || len(idx.Columns) != 1 || idx.Columns[0] != c.Name || idx.Unsupported != "" || pgXuguIndexReason(idx) != "" {
			continue
		}
		unique = true
		if !create {
			continue
		}
		keyName := idx.IndexName
		if idx.PG != nil && idx.PG.ConstraintName != "" {
			keyName = idx.PG.ConstraintName
		}
		if slices.Contains(idx.Descending, true) {
			return false, pgXuguSourceError(fmt.Errorf("列 %s 的降序唯一键 %s 无法用虚谷 IDENTITY 的索引表示", c.Name, keyName), idx.Definition)
		}
		if c.XuguIdentityKeyName != "" && keyName != "" && c.XuguIdentityKeyName != keyName {
			return false, pgXuguSourceError(fmt.Errorf("列 %s 上的具名键 %s 和 %s 不能同时保留在一个虚谷 IDENTITY 上", c.Name, c.XuguIdentityKeyName, keyName), idx.Definition)
		}
		if keyName != "" {
			c.XuguIdentityKeyName = keyName
		}
		c.XuguIdentityPrimaryKey = c.XuguIdentityPrimaryKey || idx.IsPrimary
	}
	return unique, nil
}

func pgXuguNextIdentity(next, step, maximum int64, observed *int64) (int64, error) {
	if next <= 0 || step <= 0 || maximum < next {
		return 0, fmt.Errorf("序列已耗尽或下一值超出目标列范围")
	}
	if observed == nil || *observed < next {
		return next, nil
	}
	delta := new(big.Int).Sub(big.NewInt(*observed), big.NewInt(next))
	delta.Quo(delta, big.NewInt(step)).Add(delta, big.NewInt(1)).Mul(delta, big.NewInt(step)).Add(delta, big.NewInt(next))
	if !delta.IsInt64() || delta.Int64() > maximum {
		return 0, fmt.Errorf("续号超出序列或目标整数范围")
	}
	return delta.Int64(), nil
}

type pgXuguDigits struct {
	integer, fraction int
	seen              bool
}

func (d *pgXuguDigits) observe(value any) error {
	if value == nil {
		return nil
	}
	integer, fraction, err := valueconv.SQLServerDecimalDigits(value)
	if err != nil {
		return err
	}
	d.integer, d.fraction = max(d.integer, integer), max(d.fraction, fraction)
	d.seen = true
	if d.integer+d.fraction > 38 {
		return fmt.Errorf("需要 %d 位整数及 %d 位小数，超过虚谷 NUMERIC 的 38 位上限", d.integer, d.fraction)
	}
	return nil
}
func (m *Migrator) preparePGXuguNumbers(ctx context.Context, t *source.PGTable, indices []int, appendOnly bool) error {
	table := t.Info.TableName
	var targets map[string]source.ColumnInfo
	if appendOnly {
		writer, ok := m.writer.(interface {
			PGXuguNumericTargets(context.Context, string) (map[string]source.ColumnInfo, error)
		})
		if !ok {
			return fmt.Errorf("无法读取已有目标表 %s 的数值精度", table)
		}
		var err error
		targets, err = writer.PGXuguNumericTargets(ctx, m.objName(table))
		if err != nil {
			return err
		}
	}
	names := make([]string, len(indices))
	digits := make([]pgXuguDigits, len(indices))
	for i, index := range indices {
		c := &t.Info.Columns[index]
		names[i] = c.Name
		if appendOnly {
			dst, ok := targets[m.targetColumn(table, c.Name)]
			if !ok || dst.Precision < 1 || dst.Precision > 38 || dst.Scale < 0 || dst.Scale > dst.Precision {
				return fmt.Errorf("目标列 %s 缺少有效的 NUMERIC 精度", c.Name)
			}
			c.Precision, c.Scale = dst.Precision, dst.Scale
		} else {
			v, err := dialect.PGXuguNumericDefaultLiteral(*c)
			if err == nil {
				err = digits[i].observe(v)
			}
			if err != nil {
				return pgXuguColumnExpressionError(*c, fmt.Errorf("列 %s 默认值: %w", c.Name, err))
			}
		}
	}
	r, ok := pgXuguOriginalReader(m.reader).(pgMySQLNumericStreamReader)
	if !ok {
		return fmt.Errorf("源库缺少定点数精确扫描能力")
	}
	batch := m.cfg.PageSize
	if batch < 1 {
		batch = 2000
	}
	err := r.StreamPGMySQLNumericRows(ctx, table, names, min(batch, 20000), func(cols, _ []string, rows [][]any) error {
		if !slices.Equal(cols, names) {
			return fmt.Errorf("源表 %s 数值扫描列与计划不符", table)
		}
		for _, row := range rows {
			if len(row) != len(names) {
				return fmt.Errorf("源表 %s 数值扫描返回异常列数", table)
			}
			for i, value := range row {
				if err := digits[i].observe(value); err != nil {
					return fmt.Errorf("列 %s: %w", names[i], err)
				}
				c := t.Info.Columns[indices[i]]
				if appendOnly && (int64(digits[i].integer) > c.Precision-c.Scale || int64(digits[i].fraction) > c.Scale) {
					return fmt.Errorf("列 %s 不能无损追加至 NUMERIC(%d,%d)", c.Name, c.Precision, c.Scale)
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i, index := range indices {
		c := &t.Info.Columns[index]
		if appendOnly {
			continue
		}
		d := digits[i]
		c.PGXuguInferredNumeric = true
		c.PGXuguEmptyNumeric = !d.seen
		c.Precision, c.Scale = int64(max(1, d.integer+d.fraction)), int64(d.fraction)
		if !d.seen {
			c.Precision, c.Scale = 38, 6
		}
	}
	return nil
}

// Coordinate inferred FK endpoints as a group, including transitive and
// composite relationships. A fixed declaration remains authoritative.
func coordinatePGXuguNumericFKs(snap *source.PGSnapshot, blocked func(string) bool) map[string]error {
	type key struct{ table, column string }
	nodes := make(map[key]*source.ColumnInfo)
	edges := make(map[key][]key)
	for i := range snap.Tables {
		t := &snap.Tables[i]
		if blocked != nil && blocked(t.Info.TableName) {
			continue
		}
		for j := range t.Info.Columns {
			c := &t.Info.Columns[j]
			if typemap.PGOracleBaseType(c.DataType) == "numeric" {
				nodes[key{t.Info.TableName, c.Name}] = c
			}
		}
	}
	for _, t := range snap.Tables {
		for _, fk := range t.ForeignKeys {
			if fk.Unsupported != "" || fk.RefSchema != "" && fk.RefSchema != snap.Profile.Schema || len(fk.Columns) != len(fk.RefColumns) {
				continue
			}
			for i, col := range fk.Columns {
				a, b := key{t.Info.TableName, col}, key{fk.RefTable, fk.RefColumns[i]}
				if nodes[a] != nil && nodes[b] != nil {
					edges[a] = append(edges[a], b)
					edges[b] = append(edges[b], a)
				}
			}
		}
	}
	seen := map[key]bool{}
	failures := map[string]error{}
	for first := range edges {
		if seen[first] {
			continue
		}
		group := []key{first}
		seen[first] = true
		var integer, scale int64
		var fixed *source.ColumnInfo
		inferred, incompatible, observed := false, false, false
		for i := 0; i < len(group); i++ {
			k := group[i]
			c := nodes[k]
			if c.PGXuguInferredNumeric {
				inferred = true
			} else if fixed == nil {
				fixed = c
			} else if fixed.Precision != c.Precision || fixed.Scale != c.Scale {
				incompatible = true
			}
			if !c.PGXuguEmptyNumeric {
				integer = max(integer, c.Precision-c.Scale)
				scale = max(scale, c.Scale)
				observed = true
			}
			for _, next := range edges[k] {
				if !seen[next] {
					group = append(group, next)
					seen[next] = true
				}
			}
		}
		if !inferred {
			continue
		}
		if !observed {
			integer, scale = 32, 6
		}
		if integer+scale > 38 || fixed != nil && (integer > fixed.Precision-fixed.Scale || scale > fixed.Scale) {
			incompatible = true
		}
		for _, k := range group {
			c := nodes[k]
			if !c.PGXuguInferredNumeric {
				continue
			}
			if incompatible {
				failures[k.table] = fmt.Errorf("列 %s 的数据和外键两端不能使用相同的无损虚谷 NUMERIC 精度", k.column)
			} else {
				c.Precision, c.Scale = integer+scale, scale
			}
		}
	}
	return failures
}
