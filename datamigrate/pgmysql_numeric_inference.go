package datamigrate

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/valueconv"
	"github.com/shopspring/decimal"
)

// Integer and fractional maxima may come from different rows or FK endpoints.
type pgMySQLNumericRange struct {
	integerDigits, scale          int
	seen, beyondInt, beyondBigInt bool
}

func (r *pgMySQLNumericRange) observe(v any) error {
	if v == nil {
		return nil
	}
	n, err := decimal.NewFromString(valueconv.OracleText(v))
	if err != nil {
		return fmt.Errorf("非有限或非法 NUMERIC")
	}
	integer, fraction := valueconv.DecimalDigits(n)
	r.integerDigits, r.scale = max(r.integerDigits, integer), max(r.scale, fraction)
	r.seen = true
	if r.scale > 30 || r.integerDigits+r.scale > 65 {
		return fmt.Errorf("需要 %d 位整数、%d 位小数，超出 MySQL DECIMAL 总精度 65 或小数位 30 的上限", r.integerDigits, r.scale)
	}
	if fraction == 0 && integer >= 10 {
		whole := n.BigInt()
		if !whole.IsInt64() {
			r.beyondBigInt = true
		} else if i := whole.Int64(); i < math.MinInt32 || i > math.MaxInt32 {
			r.beyondInt = true
		}
	}
	return nil
}

func (r pgMySQLNumericRange) binding() PGMySQLNumericOverride {
	switch {
	case r.scale > 0:
		scale := min(max(6, r.scale), 65-r.integerDigits)
		return PGMySQLNumericOverride{Type: "DECIMAL", Precision: int64(max(20, r.integerDigits) + scale), Scale: int64(scale)}
	case r.beyondBigInt:
		return PGMySQLNumericOverride{Type: "DECIMAL", Precision: int64(r.integerDigits)}
	case r.beyondInt:
		return PGMySQLNumericOverride{Type: "BIGINT"}
	default:
		return PGMySQLNumericOverride{Type: "INT"}
	}
}

func pgMySQLDefaultRange(c source.ColumnInfo, version dialect.MySQLVersion) (pgMySQLNumericRange, error) {
	var r pgMySQLNumericRange
	v, err := dialect.PGNumericDefaultLiteral(c, version)
	if err == nil {
		err = r.observe(v)
	}
	return r, err
}

// Plan on private column slices before generating any type-dependent DDL.
// A manual preview uses only literal defaults. Run also streams the selected
// columns and validates the table's other fixed numeric mappings in that scan.
func (m *Migrator) inferPGMySQLNumericColumns(ctx context.Context, p *PGMySQLPreflight, tables []source.PGTable, excluded map[ObjectRef]bool, log *Logger) map[string]bool {
	scanned := map[string]bool{}
	ranges := map[[2]string]pgMySQLNumericRange{}
	var finish func(error, []CompatibilityIssue)
	var taskErr error
	start := len(p.Issues)
	for _, t := range tables {
		ref := tableRef(t.Info.TableName)
		if p.globalError || p.objectBlocked(ref) {
			continue
		}
		infer := map[string]*pgMySQLNumericRange{}
		for _, c := range t.Info.Columns {
			if !pgMySQLUnboundedNumeric(c) || c.PGMySQLNumericType != "" {
				continue
			}
			r, err := pgMySQLDefaultRange(c, p.Target.Parsed)
			if err != nil {
				p.add(ref, fmt.Sprintf("列 %s 默认值: %v", c.Name, err), true)
				break
			}
			infer[c.Name] = &r
		}
		if len(infer) == 0 || p.objectBlocked(ref) {
			continue
		}
		if log != nil {
			if finish == nil {
				finish = startPGMySQLPreparationStage(ctx, log, "推断无界数值列类型")
				p.CheckScope = "structure_and_numeric"
				p.ScopeNote = strings.TrimSpace(p.ScopeNote + " 根据源列全量数据和常量默认值确定无界数值类型。")
			}
			cols := pgMySQLNumericValidationColumns(t.Info.Columns)
			if m.cfg.Content == "schema_only" {
				cols = slices.DeleteFunc(cols, func(c source.ColumnInfo) bool { return infer[c.Name] == nil && c.PGMySQLNumericType == "" })
			}
			n, err := checkPGMySQLNumericTable(ctx, m.reader, ref.Name, pgPrimary(t), cols, m.pgMySQLNumericBatchSize(), infer)
			p.RowsChecked += n
			if err != nil {
				if m.stopMigrationTask(ctx, err) || ctx.Err() != nil {
					taskErr = err
					p.add(ObjectRef{Kind: "metadata", Name: "数值校验"}, err.Error(), false)
					break
				}
				p.add(ref, err.Error(), true)
				continue
			}
			scanned[ref.Name] = true
		}
		for name, r := range infer {
			ranges[[2]string{ref.Name, name}] = *r
		}
	}
	fkBindings := pgMySQLForeignKeyBindings(tables, p.Source.Schema, excluded, ranges)
	for _, t := range tables {
		ref := tableRef(t.Info.TableName)
		if p.globalError || p.objectBlocked(ref) {
			continue
		}
		for i, c := range t.Info.Columns {
			key := [2]string{ref.Name, c.Name}
			r, ok := ranges[key]
			if !ok {
				continue
			}
			binding := r.binding()
			fromFK := false
			if fk, ok := fkBindings[key]; ok && fk != binding {
				binding, fromFK = fk, true
			}
			t.Info.Columns[i] = binding.apply(c)
			typ := canonicalPGMySQLNumericOverride(binding)
			switch {
			case log == nil:
				if p.pendingNumeric == nil {
					p.pendingNumeric = make(map[[2]string]bool)
				}
				p.pendingNumeric[key] = true
				p.warn(ref, fmt.Sprintf("列 %s 为无界 NUMERIC，类型待任务启动时推断，结构预览暂用 %s", c.Name, typ))
			case fromFK:
				reason := fmt.Sprintf("列 %s 按外键两端的共同范围使用 %s", c.Name, typ)
				if !r.seen {
					reason += "（本列没有非空数据或数值默认值）"
				}
				p.warn(ref, reason)
			case !r.seen:
				p.warn(ref, fmt.Sprintf("列 %s 没有非空数据或数值默认值，使用 INT", c.Name))
			default:
				p.warn(ref, fmt.Sprintf("列 %s: 无界 NUMERIC → %s（需要 %d 位整数、%d 位小数）", c.Name, typ, r.integerDigits, r.scale))
			}
		}
		if m.partitionState != nil {
			if part := m.partitionState.tables[ref.Name]; part != nil {
				if err := p.checkPGMySQLNumericPartition(t, part.Source); err != nil {
					p.add(ref, err.Error(), true)
				}
			}
		}
	}
	if finish != nil {
		finish(taskErr, p.Issues[start:])
	}
	return scanned
}

// RANGE/LIST COLUMNS needs integer keys for mapped PG numerics. Check native
// partition boundaries against the same signed type that the CREATE will use.
func (p *PGMySQLPreflight) checkPGMySQLNumericPartition(t source.PGTable, spec *source.PartitionSpec) error {
	if spec == nil {
		return nil
	}
	for i, key := range spec.Keys {
		at := slices.IndexFunc(t.Info.Columns, func(c source.ColumnInfo) bool { return c.Name == key.Column && c.PGMySQLNumericType != "" })
		if at < 0 {
			continue
		}
		c := t.Info.Columns[at]
		if c.PGMySQLNumericType == "DECIMAL" {
			return fmt.Errorf("分区键列 %s 映射为 DECIMAL(%d,%d)，MySQL RANGE/LIST COLUMNS 分区键不支持 DECIMAL", c.Name, c.Precision, c.Scale)
		}
		if p.pendingNumeric[[2]string{t.Info.TableName, c.Name}] {
			continue
		}
		for _, part := range spec.Partitions {
			for _, tuple := range append([][]source.PartitionValue{part.Lower, part.Upper}, part.Values...) {
				if i < len(tuple) && tuple[i].Kind == "number" {
					if _, err := valueconv.PGMySQLValue(tuple[i].Text, c); err != nil {
						return fmt.Errorf("分区 %s 的边界无法写入列 %s 的目标类型 %s: %w", part.Name, c.Name, c.PGMySQLNumericType, err)
					}
				}
			}
		}
	}
	for _, part := range spec.Partitions {
		if err := p.checkPGMySQLNumericPartition(t, part.Subpartition); err != nil {
			return err
		}
	}
	return nil
}

// Each connected set of inferred FK columns shares the capacity of its
// largest values, including through composite keys and transitive references.
func pgMySQLForeignKeyBindings(tables []source.PGTable, schema string, excluded map[ObjectRef]bool, ranges map[[2]string]pgMySQLNumericRange) map[[2]string]PGMySQLNumericOverride {
	if len(ranges) == 0 {
		return nil
	}
	neighbors := map[[2]string][][2]string{}
	for _, t := range tables {
		for _, fk := range t.ForeignKeys {
			if fk.RefSchema != schema || fk.Unsupported != "" || fk.OnDelete == "SET DEFAULT" || fk.OnUpdate == "SET DEFAULT" ||
				excluded[ObjectRef{"foreign_key", fk.TableName, fk.ConstraintName}] || len(fk.Columns) != len(fk.RefColumns) {
				continue
			}
			for i, name := range fk.Columns {
				a, b := [2]string{fk.TableName, name}, [2]string{fk.RefTable, fk.RefColumns[i]}
				_, hasA := ranges[a]
				_, hasB := ranges[b]
				if hasA && hasB {
					neighbors[a] = append(neighbors[a], b)
					neighbors[b] = append(neighbors[b], a)
				}
			}
		}
	}
	visited := map[[2]string]bool{}
	bindings := map[[2]string]PGMySQLNumericOverride{}
	for root := range neighbors {
		if visited[root] {
			continue
		}
		group := [][2]string{root}
		visited[root] = true
		var combined pgMySQLNumericRange
		for i := 0; i < len(group); i++ {
			key := group[i]
			r := ranges[key]
			combined.integerDigits = max(combined.integerDigits, r.integerDigits)
			combined.scale = max(combined.scale, r.scale)
			combined.seen = combined.seen || r.seen
			combined.beyondInt = combined.beyondInt || r.beyondInt
			combined.beyondBigInt = combined.beyondBigInt || r.beyondBigInt
			for _, next := range neighbors[key] {
				if !visited[next] {
					visited[next] = true
					group = append(group, next)
				}
			}
		}
		if combined.integerDigits+combined.scale > 65 {
			continue // The existing FK type check reports the incompatible definitions.
		}
		binding := combined.binding()
		for _, key := range group {
			bindings[key] = binding
		}
	}
	return bindings
}
