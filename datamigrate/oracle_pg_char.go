package datamigrate

import (
	"context"
	"fmt"
	"math"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

// ValidateCharLengthOptions checks an explicit multiplier. Missing values in
// old task records are handled separately from an explicitly submitted zero.
func ValidateCharLengthOptions(multiplier float64, scaleFixed, charInLength, useNvarchar2 bool) error {
	if multiplier < 1 || multiplier > 10 || math.Round(multiplier*10)/10 != multiplier {
		return fmt.Errorf("字段长度放大倍数须为 1～10，最多一位小数")
	}
	if (multiplier > 1 || scaleFixed) && (charInLength || useNvarchar2) {
		return fmt.Errorf("字段长度放大不能与 char 长度单位（CHAR）或使用 nvarchar2 同时启用")
	}
	return nil
}

func (cfg Config) columnTypeOptions() dialect.TypeOpt {
	opt := dialect.TypeOpt{CharInLength: cfg.CharInLength, UseNvarchar2: cfg.UseNvarchar2}
	if cfg.Content != "data_only" && !cfg.objectMode() && len(cfg.ViewNames) == 0 && cfg.MigrationPurpose != "cdc" {
		opt.CharLengthMultiplier = cfg.CharLengthMultiplier
		opt.ScaleFixedChar = cfg.ScaleFixedChar
	}
	return opt
}

func (m *Migrator) scalesOracleCharColumns() bool {
	return m.cfg.columnTypeOptions().CharLengthMultiplier > 1 &&
		m.reader.DBType() == "oracle" && source.IsPGFamily(m.writer.DBType())
}

// Probe only declarations that change. Cache successes and rejections within
// this preflight, never across a manual check and the subsequent real run.
func (m *Migrator) preflightOracleCharLengths(ctx context.Context, p *PartitionPreflight) error {
	checker, ok := m.writer.(target.PGCharTypeChecker)
	if !ok {
		return fmt.Errorf("目标 %s 无法检查放大后的字符类型", m.writer.DBType())
	}
	opt := m.cfg.columnTypeOptions()
	// Partition roots have already been read. Keep concurrent Oracle catalog
	// reads for the remaining tables and share this snapshot with CREATE.
	var ordinary []string
	for _, t := range p.Tables {
		if t.Source == nil && !m.partitionState.blocked[t.SourceTable] {
			ordinary = append(ordinary, t.SourceTable)
		}
	}
	prepared, err := m.prewarmSourceTableDDL(ctx, ordinary, nil)
	if err != nil {
		return err
	}
	checked := make(map[string]error)
	for _, t := range p.Tables {
		if m.partitionState.blocked[t.SourceTable] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		result, found := prepared[t.SourceTable]
		if !found {
			result.info, result.err = m.sourceTableDDLInfo(ctx, t.SourceTable)
		}
		info, err := result.info, result.err
		if err != nil {
			if isMigrationTaskError(err) {
				return err
			}
			m.blockPartitionTable(t, fmt.Errorf("读取字符列定义失败: %w", err))
			continue
		}
		if info == nil || len(info.Columns) == 0 {
			m.blockPartitionTable(t, fmt.Errorf("表 %s 缺少列元数据", t.SourceTable))
			continue
		}
		for _, col := range info.Columns {
			if !dialect.ShouldScaleOracleChar(col, opt) {
				continue
			}
			if col.Length <= 0 {
				m.blockPartitionTable(t, fmt.Errorf("表 %s 列 %s 的源长度 %d 无效，无法放大 %g 倍", t.SourceTable, col.Name, col.Length, opt.CharLengthMultiplier))
				break
			}
			decl := m.writer.Dialect().MapType(col, "oracle", opt)
			err, seen := checked[decl]
			if !seen {
				err = checker.CheckPGCharType(ctx, decl)
				checked[decl] = err
			}
			if err != nil {
				cause := fmt.Errorf("表 %s 列 %s 原长度 %d，放大 %g 倍后目标类型 %s 检查失败: %w",
					t.SourceTable, col.Name, col.Length, opt.CharLengthMultiplier, decl, err)
				if isMigrationTaskError(err) {
					return cause
				}
				m.blockPartitionTable(t, cause)
				break
			}
		}
	}
	return ctx.Err()
}
