package handler

import (
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/repair"
	"dbgold/store"
)

func isMySQLNativePair(src, dst string) bool { return src == "mysql" && dst == "mysql" }

// Preview accepts object and view selections. Starting an ordinary task with
// either would otherwise silently broaden a narrow request to the whole DB.
func (req *startDataMigrationRequest) resolveMigrationOptions(src, dst string, preview bool) error {
	if err := req.resolveRestrictTableDrop(src, dst); err != nil {
		return err
	}
	if err := req.validateCharLengthOptions(src, dst); err != nil {
		return err
	}
	if isGBase8aPair(src, dst) {
		return req.resolveGBase8aOptions(src, preview)
	}
	if len(req.GBase8aDistributions) != 0 {
		return fmt.Errorf("逐表分布配置仅适用于迁往 GBase 8a 的表任务")
	}
	if !isMySQLNativePair(src, dst) {
		return req.resolvePGFamilyOptions(src, dst, preview)
	}
	if req.MigrateRoutines != nil && *req.MigrateRoutines || len(req.RoutineNames) > 0 {
		return fmt.Errorf("MySQL 互迁暂不支持迁移函数和存储过程")
	}
	if err := validateMigrationSelection(src, dst, req.MigrateObjects, req.TableNames, req.RoutineNames); err != nil {
		return err
	}
	if len(req.TableNames) > 0 && len(req.MigrateObjects) == 0 {
		return fmt.Errorf("指定对象表名时必须选择迁移对象类型")
	}
	if len(req.MigrateObjects)+len(req.ViewNames) > 0 {
		if !preview || len(req.MigrateObjects) > 0 && len(req.ViewNames) > 0 || req.MigrateMode != "all" || req.TableFilter != "" {
			return fmt.Errorf("表、对象和视图须分别选择迁移范围并使用对应的迁移入口")
		}
		if err := validateMySQLViewNames(req.ViewNames); err != nil {
			return err
		}
		req.MigrateContent = "schema_only"
		triggers := slices.Contains(req.MigrateObjects, "triggers")
		req.MigrateTriggers = &triggers
		req.OverwriteExisting = false
	}
	switch req.MigrateContent {
	case "":
		req.MigrateContent = "both"
	case "both", "schema_only":
	case "data_only":
		if req.OverwriteExisting {
			return fmt.Errorf("仅迁移数据时不能覆盖重建同名表")
		}
	default:
		return fmt.Errorf("MySQL 互迁的 migrate_content 只支持 both、schema_only 或 data_only")
	}
	if err := validateDataValidationMode(req.MigrateContent, req.ValidateData); err != nil {
		return err
	}
	if req.MigrateTriggers != nil && *req.MigrateTriggers && req.MigrateContent == "data_only" {
		return fmt.Errorf("仅迁移数据时不能启用触发器迁移")
	}
	req.CharInLength, req.UseNvarchar2, req.Distributed = false, false, false
	if len(req.ViewNames) == 0 {
		req.StripViewSchemas = ""
	}
	return nil
}

func validateMySQLViewNames(names []string) error {
	for _, name := range names {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("视图名不能为空")
		}
	}
	return nil
}

// Repair may replay a frozen DDL without opening a source reader. Compare the
// original effective source DB with the bound target DB, not the DSN defaults.
func sameMySQLRepairDatabase(j *store.DataMigrationJob, b *store.MigrationRepairBinding, dst *store.Connection) bool {
	if !isMySQLNativePair(j.SrcDBType, j.DstDBType) {
		return false
	}
	database := b.SourceDatabase
	if database == "" {
		database = j.SourceDatabase
	}
	if database == "" {
		database = j.SrcConnDatabase
	}
	if database == "" || database != b.TargetSchema || j.SrcConnPort != dst.Port {
		return false
	}
	src := &store.Connection{DBType: "mysql", Host: j.SrcConnHost, Port: j.SrcConnPort, Database: database}
	target := *dst
	target.Database = b.TargetSchema
	return migrationScope(src, "") == migrationScope(&target, "")
}

// Old MySQL → MySQL jobs used editable generic SQL. Only new native plans
// are immutable, even if the object is a diagnostic and has no executable SQL.
func nativeMySQLRepair(j *store.DataMigrationJob, o repair.Object) bool {
	return j.MySQLNative || o.NativeMySQL != nil || o.NativeMySQLFingerprint != ""
}

func validateMySQLRepairBinding(j *store.DataMigrationJob, b *store.MigrationRepairBinding, o repair.Object) error {
	if !nativeMySQLRepair(j, o) {
		return nil
	}
	if !isMySQLNativePair(j.SrcDBType, j.DstDBType) || b.TargetSchema == "" || b.TargetSchema != o.Schema || !o.TrustedNativeMySQL() || o.NativeMySQL.SourceSchema != b.SourceDatabase {
		return fmt.Errorf("MySQL 互迁修复计划与原任务或绑定的数据库不一致")
	}
	return nil
}

func sameMySQLRepairPlan(o, dep repair.Object) bool {
	return o.NativeMySQL != nil && dep.TrustedNativeMySQL() && dep.Schema == o.Schema && dep.NativeMySQL.SourceUUID == o.NativeMySQL.SourceUUID && dep.NativeMySQL.TargetUUID == o.NativeMySQL.TargetUUID && dep.NativeMySQL.SourceSchema == o.NativeMySQL.SourceSchema
}

func nativeMySQLReusedTable(o repair.Object) bool {
	return o.NativeMySQL != nil && o.Kind == "table" && o.Status == "reused" && len(o.Units) == 0 && o.Error == ""
}
