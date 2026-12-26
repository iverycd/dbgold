package handler

import (
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate"
	"dbgold/datamigrate/source"
)

// Missing inputs, including old assessments, retain the original column size.
// A caller-supplied zero must reach validation instead of becoming the default.
func effectiveCharLengthMultiplier(value *float64) float64 {
	if value == nil {
		return 1
	}
	return *value
}

func supportsCharLengthScaling(src, dst, content string) bool {
	return src == "oracle" && source.IsPGFamily(dst) &&
		(content == "" || content == "both" || content == "schema_only")
}

func (req *startDataMigrationRequest) resolveRestrictTableDrop(src, dst string) error {
	if !req.RestrictTableDrop {
		return nil
	}
	if len(req.MigrateObjects)+len(req.ViewNames)+len(req.TableNames)+len(req.RoutineNames) > 0 {
		return fmt.Errorf("非级联删表选项仅适用于普通表迁移")
	}
	// Include already uses restrictive DROP. Data-only jobs never drop tables.
	if req.MigrateMode == "include" || req.MigrateContent == "data_only" {
		req.RestrictTableDrop = false
		return nil
	}
	if !datamigrate.SupportsRestrictTableDrop(src, dst, req.MigrateMode, req.MigrateContent) {
		return fmt.Errorf("非级联删表选项仅适用于 MySQL → PG 系目标的全库或排除指定表建表任务")
	}
	return nil
}

func (req *startDataMigrationRequest) validateCharLengthOptions(src, dst string) error {
	factor := effectiveCharLengthMultiplier(req.CharLengthMultiplier)
	if factor == 1 && !req.ScaleFixedChar {
		return nil
	}
	if !supportsCharLengthScaling(src, dst, req.MigrateContent) ||
		len(req.MigrateObjects)+len(req.ViewNames)+len(req.TableNames)+len(req.RoutineNames) > 0 {
		return fmt.Errorf("字符长度放大仅适用于 Oracle → PG 系目标的建表任务")
	}
	return datamigrate.ValidateCharLengthOptions(factor, req.ScaleFixedChar, req.CharInLength, req.UseNvarchar2)
}

func validateObjectMigrationOptions(src, dst string, objects []string) error {
	if isGBase8aPair(src, dst) {
		for _, name := range objects {
			switch name {
			case "indexes", "comments":
			case "functions", "procedures":
				if src != "mysql" {
					return fmt.Errorf("迁往 GBase 8a 时仅 MySQL 源库支持迁移函数和存储过程")
				}
			default:
				return fmt.Errorf("GBase 8a 暂不支持单独迁移此对象类型 %s", name)
			}
		}
	}
	if dst == "mongodb" {
		return fmt.Errorf("MongoDB 不支持单独迁移关系型对象")
	}
	if dst == "xugu" && slices.Contains(objects, "sequences") {
		return fmt.Errorf("虚谷自增列随建表迁移，暂不支持单独迁移序列")
	}
	return validateCheckConstraintMigration(src, dst, objects)
}

func validateCheckConstraintMigration(src, dst string, objects []string) error {
	if !slices.Contains(objects, "check_constraints") {
		return nil
	}
	for _, pair := range supportedPairs {
		if pair.Source == src && pair.Target == dst && pair.SupportsCheckConstraints {
			return nil
		}
	}
	return fmt.Errorf("%s → %s 暂不支持单独迁移 CHECK 约束", src, dst)
}

// resolveChangeOwner preserves explicit choices, including false. Only PostgreSQL
// compatible targets default to changing the owner to the schema's namesake role.
func resolveChangeOwner(targetType string, requested *bool) bool {
	if targetType == "oracle" || targetType == "xugu" {
		return false
	}
	if requested != nil {
		return *requested
	}
	switch targetType {
	case "postgres", "gaussdb", "seabox", "highgo", "vastbase", "gbase", "kingbase":
		return true
	default:
		return false
	}
}

func resolveOwnerAndDistribution(src, dst string, changeOwner, distributed bool) (bool, bool) {
	if isPGFamilyPair(src, dst) {
		return changeOwner, false
	}
	if isMySQLNativePair(src, dst) || dst == "gbase8a" || dst == "xugu" || src == "oscar" && (dst == "mysql" || dst == "dameng") {
		return false, false
	}
	return changeOwner, distributed
}

func isPGXuguPair(src, dst string) bool {
	return dst == "xugu" && source.IsPGFamily(src)
}

func validatePGXuguContent(src, dst, content string) error {
	if isPGXuguPair(src, dst) && content != "" && content != "both" && content != "schema_only" && content != "data_only" {
		return fmt.Errorf("PG 内核到虚谷的 migrate_content 只支持 both、schema_only 或 data_only")
	}
	return nil
}

func validateXuguContentScan(target string, enabled bool) error {
	if target == "xugu" && enabled {
		return fmt.Errorf("虚谷目标支持行数核对，暂不支持逐行内容校验")
	}
	return nil
}

func validateViewMigration(src, dst string) error {
	if dst == "mongodb" {
		return fmt.Errorf("MongoDB 不支持迁移视图")
	}
	if isDamengNativePair(src, dst) {
		return fmt.Errorf("达梦同库迁移请使用 Schema 全对象迁移，不支持仅迁移视图")
	}
	if isOscarDamengPair(src, dst) {
		return fmt.Errorf("神通 → 达梦暂不支持单独迁移视图")
	}
	return nil
}

func normalizeOscarDamengRequest(req *startDataMigrationRequest) {
	req.LowerCaseNames, req.CharInLength, req.UseNvarchar2 = false, true, false
	req.StripViewSchemas = ""
	req.IntraTableParallel = 1
}

// Native DM8 migration preserves the complete schema rather than table subsets.
func normalizeDamengNativeRequest(req *startDataMigrationRequest) error {
	if req.MigrateMode != "all" || strings.TrimSpace(req.TableFilter) != "" || len(req.ExcludedObjects) != 0 || (req.MigrateContent != "" && req.MigrateContent != "both") {
		return fmt.Errorf("达梦同库迁移只支持整个 Schema 的全部对象和数据，不能筛选表、排除对象或仅迁移结构/数据")
	}
	req.MigrateContent = "both"
	enabled := true
	req.MigrateTriggers = &enabled
	req.LowerCaseNames, req.CharInLength, req.UseNvarchar2, req.Distributed = false, false, false, false
	disabled := false
	req.ChangeOwner = &disabled
	req.StripViewSchemas = ""
	return nil
}

// Defaults apply only when creating a request. Saved jobs and repair Config
// retain their resolved bool so old migrations never gain triggers implicitly.
func resolveTriggerMigration(src, dst, content string, requested *bool) bool {
	if requested != nil {
		return *requested
	}
	return (src == "mysql" || isPGFamilyPair(src, dst)) && supportsTriggerMigration(src, dst) && content != "data_only"
}

// Only newly submitted ordinary data loads receive this default. Saved empty
// strategies still describe scalar writes, including records predating the option.
func resolveDamengWriteStrategy(requested, src, dst, content string) string {
	if src != "mysql" || dst != "dameng" || (content != "" && content != "both" && content != "data_only") {
		return ""
	}
	if requested == "" {
		return "batch"
	}
	return requested
}

// JSON binding checks the enum. Preflight and start share the same resolution;
// a mixed Excel batch instead ignores its common option on ineligible rows.
func (req *startDataMigrationRequest) resolveCopyStrategies(src, dst, content string) error {
	if req.OracleReadStrategy != "" {
		if src != "oracle" || dst != "gaussdb" {
			return fmt.Errorf("Oracle 普通表读取方式仅支持 Oracle → GaussDB 迁移")
		}
		if (content != "" && content != "both" && content != "data_only") || len(req.MigrateObjects)+len(req.ViewNames)+len(req.TableNames) != 0 {
			return fmt.Errorf("Oracle 普通表读取方式仅适用于包含表数据的迁移，请使用表筛选条件选择迁移范围")
		}
		if req.MySQLReadStrategy != "" {
			return fmt.Errorf("不能同时指定 Oracle 和 MySQL 读取方式")
		}
	}
	if err := validatePGXuguContent(src, dst, req.MigrateContent); err != nil {
		return err
	}
	if isPGXuguPair(src, dst) {
		req.IntraTableParallel, req.StripViewSchemas = 1, ""
	}
	if err := validateXuguContentScan(dst, req.ValidateData); err != nil {
		return err
	}
	if dst == "xugu" {
		req.CharInLength, req.UseNvarchar2, req.Distributed = false, false, false
	}
	write := resolveDamengWriteStrategy(req.DamengWriteStrategy, src, dst, content)
	if write == "" && req.DamengWriteStrategy != "" {
		if src != "mysql" || dst != "dameng" {
			return fmt.Errorf("达梦普通表写入方式仅支持 MySQL → 达梦迁移")
		}
		return fmt.Errorf("达梦普通表写入方式仅适用于包含表数据的迁移")
	}
	req.DamengWriteStrategy = write
	if isMySQLNativePair(src, dst) {
		if content == "schema_only" {
			if req.MySQLReadStrategy != "" {
				return fmt.Errorf("MySQL 读取方式仅适用于包含表数据的迁移")
			}
			return nil
		}
		switch req.MySQLReadStrategy {
		case "":
			req.MySQLReadStrategy = "stream"
		case "stream", "offset":
		default:
			return fmt.Errorf("mysql_read_strategy 只支持 stream 或 offset")
		}
		return nil
	}
	if req.MySQLReadStrategy != "stream" {
		return nil
	}
	if src != "mysql" || dst != "gaussdb" {
		return fmt.Errorf("流式读取仅支持 MySQL → GaussDB 或 MySQL → MySQL 迁移")
	}
	if content != "" && content != "both" && content != "data_only" {
		return fmt.Errorf("流式读取仅适用于包含表数据的迁移")
	}
	return nil
}
