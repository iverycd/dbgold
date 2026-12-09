package handler

import (
	"encoding/json"
	"fmt"
	"strings"

	"dbgold/datamigrate/repair"
	"dbgold/store"
	"gorm.io/gorm"
)

func canEditXuguManualDDL(j *store.DataMigrationJob, o repair.Object) bool {
	if j.SrcDBType != "mysql" || j.DstDBType != "xugu" ||
		o.DiagnosticOnly || o.PartitionPlan != nil || o.Native != nil ||
		strings.TrimSpace(o.Schema) == "" || strings.TrimSpace(o.TargetName) == "" {
		return false
	}
	switch o.Status {
	case "failed", "pending", "blocked", "cancelled", "rolled_back", "draft":
	default:
		return false
	}
	if slicesContainUncertainManualUnits(o.Units) {
		return false
	}
	for _, unit := range o.Units {
		if unit.Status == "succeeded" && !unit.Destructive {
			return false
		}
	}
	switch o.Kind {
	case "view", "views":
		return true
	case "table", "tables":
		// Report-only failures may retain the source spelling as TargetName.
		return !o.Legacy
	case "primary_key", "primary_keys", "primaryKeys":
		return !o.Legacy && strings.TrimSpace(o.Table) != ""
	case "foreign_key", "foreign_keys", "constraints":
		return o.ForeignKey != nil && o.ForeignKey.RefTable != "" && strings.TrimSpace(o.Table) != "" &&
			o.ForeignKey.TableName == o.Table && o.ForeignKey.ConstraintName == o.TargetName
	case "comment", "comments":
		return o.Comment != nil && o.Comment.TableName == o.Table && strings.TrimSpace(o.Table) != ""
	case "index", "indexes":
		// Only the server-captured job config grants this capability. A later
		// connection binding or draft must not turn a historical index editable.
		var config struct{ XuguIndexRepair bool }
		return strings.TrimSpace(o.Table) != "" &&
			json.Unmarshal([]byte(j.RepairConfigJSON), &config) == nil && config.XuguIndexRepair
	default:
		return false
	}
}

func checkXuguManualRepair(j *store.DataMigrationJob, b *store.MigrationRepairBinding, o repair.Object) error {
	if !canEditXuguManualDDL(j, o) {
		return fmt.Errorf("此虚谷对象仅供查看，当前记录不支持编辑或执行 DDL")
	}
	if b.TargetSchema != o.Schema || (j.DstSchema != "" && b.TargetSchema != j.DstSchema) {
		return fmt.Errorf("虚谷修复对象必须使用原迁移任务的目标 Schema")
	}
	return nil
}

func checkXuguRepairTarget(j *store.DataMigrationJob, b *store.MigrationRepairBinding, dst *store.Connection) error {
	if b.TargetSchema == "" || (j.DstSchema != "" && b.TargetSchema != j.DstSchema) {
		return fmt.Errorf("虚谷 DDL 修复需要原迁移任务的目标 Schema")
	}
	if err := checkRepairConnection(j, dst, false); err != nil {
		return err
	}
	if b.TargetFingerprint != "" {
		if b.TargetFingerprint != connectionFingerprint(dst) {
			return fmt.Errorf("虚谷修复连接必须匹配原目标连接")
		}
		return nil
	}
	if j.DstConnHost == "" || j.DstConnPort == 0 || j.DstConnDatabase == "" || j.DstConnUsername == "" {
		return fmt.Errorf("历史任务缺少可核对的虚谷目标连接信息")
	}
	return nil
}

func rebindXuguRepairTarget(j *store.DataMigrationJob, b *store.MigrationRepairBinding, dst *store.Connection) error {
	if err := checkXuguRepairTarget(j, b, dst); err != nil {
		return err
	}
	fingerprint := connectionFingerprint(dst)
	err := store.DB.Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&store.MigrationRepairAttempt{}).Where("job_id = ? AND status = ?", j.JobID, "running").Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return store.ErrRepairConflict
		}
		result := tx.Model(&store.MigrationRepairBinding{}).Where("job_id = ? AND version = ?", j.JobID, b.Version).
			Updates(map[string]any{
				"dst_conn_id": dst.ID, "target_fingerprint": fingerprint, "version": b.Version + 1,
				"src_conn_id": b.SrcConnID, "source_fingerprint": b.SourceFingerprint, "source_database": b.SourceDatabase,
				"configured": b.Configured, "config_json": b.ConfigJSON,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return store.ErrRepairConflict
		}
		return nil
	})
	if err != nil {
		return err
	}
	b.DstConnID, b.TargetFingerprint, b.Version = dst.ID, fingerprint, b.Version+1
	return nil
}
