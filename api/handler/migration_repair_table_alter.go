package handler

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"strings"

	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/target"
	"dbgold/middleware"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var newTableAlterWriter = buildDstWriterContext
var inspectTableAlterTarget = target.InspectRepairTableTypeTarget
var planTableAlter = target.PlanRepairTableAlter
var executeTableAlter = target.ExecuteRepairTableAlter

func tableAlterBlocker(j *store.DataMigrationJob, o repair.Object) string {
	if nativeMySQLRepair(j, o) {
		return "MySQL 互迁只支持重试原始计划，不支持修改列类型"
	}
	if o.PGFamily || isPGFamilyPair(j.SrcDBType, j.DstDBType) {
		return "PG 内核互迁只支持原始计划重试，不支持修改列类型"
	}
	if (o.Kind != "table" && o.Kind != "tables") || !isSQLMigrationPair(j.SrcDBType, j.DstDBType) || strings.TrimSpace(o.TargetName) == "" {
		return "记录缺少可核验的目标表"
	}
	if j.Status == "running" || o.Status == "running" || o.DataStatus == "running" {
		return "迁移或修复仍在执行"
	}
	if o.Status == "unknown" || o.Status == "unverified" || o.Status == "needs_verification" || slicesContainUncertainManualUnits(o.Units) || o.TableAlterPlan != nil && o.TableAlterPlan.Status == "unknown" {
		return "上次执行结果未知，请核对目标列的实际类型"
	}
	if o.TableAlterPlan != nil && o.TableAlterPlan.Status == "running" {
		return "目标列类型修改仍在执行"
	}
	return ""
}

func tableAlterScope(j *store.DataMigrationJob, b *store.MigrationRepairBinding, o *repair.Object) error {
	if (o.Kind != "table" && o.Kind != "tables") || !isSQLMigrationPair(j.SrcDBType, j.DstDBType) || strings.TrimSpace(o.TargetName) == "" {
		return fmt.Errorf("记录缺少可核验的目标表")
	}
	if b.TargetSchema == "" || o.Schema != "" && b.TargetSchema != o.Schema {
		return fmt.Errorf("修改列类型需要原目标 Schema")
	}
	o.Schema = b.TargetSchema
	return nil
}

func migrationTableAlterPlan(ctx context.Context, c *gin.Context, j *store.DataMigrationJob, b *store.MigrationRepairBinding, o repair.Object, req tableTypeRepairRequest) (repair.TableAlterTarget, *repair.TableAlterPlan, error) {
	var info repair.TableAlterTarget
	if err := tableAlterScope(j, b, &o); err != nil {
		return info, nil, err
	}
	if len(req.ColumnTypes) > 0 {
		if blocker := tableAlterBlocker(j, o); blocker != "" {
			return info, nil, fmt.Errorf("%s", blocker)
		}
		if len(req.ColumnMapping) > 0 && !maps.Equal(req.ColumnMapping, o.ColumnMapping) {
			return info, nil, fmt.Errorf("修改列类型时使用目标表的实际列名")
		}
	}
	_, dst, err := resolveRepairConnections(c, j, b, false)
	if err != nil {
		return info, nil, err
	}
	if dst.DBType == "xugu" {
		if err = checkXuguRepairTarget(j, b, dst); err != nil {
			return info, nil, err
		}
	}
	w, err := newTableAlterWriter(ctx, dst, b.TargetSchema, target.ConnPoolConfig{}, j.SrcDBType)
	if err != nil {
		return info, nil, tableTypeStageError{"连接目标库", err}
	}
	defer w.Close()
	info, err = inspectTableAlterTarget(ctx, w, o)
	if err != nil {
		return info, nil, tableTypeStageError{"读取目标表列定义", err}
	}
	if !info.Exists {
		return info, nil, nil
	}
	if info.Blocker == "" {
		info.Blocker = tableAlterBlocker(j, o)
	}
	if len(req.ColumnTypes) == 0 {
		return info, nil, nil
	}
	if info.Blocker != "" {
		return info, nil, fmt.Errorf("%s", info.Blocker)
	}
	plan, units, err := planTableAlter(ctx, w, o, req.ColumnTypes)
	if err != nil {
		return info, nil, tableTypeStageError{"生成修改 SQL", err}
	}
	if plan == nil {
		return info, nil, fmt.Errorf("缺少目标列修改计划")
	}
	plan.Units, plan.Status = units, "draft"
	plan.BindingVersion, plan.ObjectVersion = b.Version, req.Version+1
	if err := validateAlterDraft(plan); err != nil {
		return info, nil, err
	}
	return info, plan, nil
}

func validateAlterDraft(plan *repair.TableAlterPlan) error {
	if plan == nil || plan.Status != "draft" || plan.TargetFingerprint == "" || len(plan.ColumnTypes) == 0 {
		return fmt.Errorf("请先生成并核对修改列类型的 SQL")
	}
	if err := validateRepairUnitSelection(plan.Units); err != nil {
		return err
	}
	for _, u := range plan.Units {
		if u.Status != "pending" || u.Destructive || !u.Selected || u.SQL != u.OriginalSQL {
			return fmt.Errorf("修改列类型仅执行完整的目标表 ALTER 计划")
		}
	}
	return nil
}

func alterPreviewFingerprint(jobID, objectID string, version int, plan *repair.TableAlterPlan) string {
	return repair.Hash([]any{"alter", jobID, objectID, version, plan})
}

func saveMigrationTableAlter(c *gin.Context, j *store.DataMigrationJob, b *store.MigrationRepairBinding, row *store.MigrationRepairObject, o repair.Object, req tableTypeRepairRequest) {
	if req.PlanFingerprint == "" || len(req.ColumnTypes) == 0 {
		repairError(c, fmt.Errorf("请先生成并核对修改列类型的 SQL"))
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), tableTypeAlterTimeout)
	defer cancel()
	info, plan, err := migrationTableAlterPlan(ctx, c, j, b, o, req)
	if err != nil {
		tableTypeRepairError(c, err)
		return
	}
	if !info.Exists || plan == nil || alterPreviewFingerprint(j.JobID, o.ID, row.Version, plan) != req.PlanFingerprint {
		repairError(c, store.ErrRepairConflict)
		return
	}
	o.TableAlterPlan = plan
	if err = store.SaveMigrationRepairObjectWithBinding(j.JobID, row.ObjectID, row.Version, b.Version, repairJSON(o)); err != nil {
		repairError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"object": repairObjectResponse(j, o), "version": row.Version + 1})
}

func executeMigrationTableAlter(c *gin.Context, j *store.DataMigrationJob, b *store.MigrationRepairBinding, row *store.MigrationRepairObject, o repair.Object, req executeMigrationRepairRequest) {
	if req.RequestID == "" || !req.Confirmed {
		repairError(c, fmt.Errorf("请核对完整 ALTER SQL 并确认执行"))
		return
	}
	hash := repair.Hash([]any{repair.TableAlterAttemptKind, o.ID, req.Version, req.Confirmed})
	if existingRepairRequest(c, j.JobID, req.RequestID, hash) {
		return
	}
	if req.Version != row.Version || o.TableAlterPlan != nil && o.TableAlterPlan.Status == "draft" && (o.TableAlterPlan.BindingVersion != b.Version || o.TableAlterPlan.ObjectVersion != row.Version) {
		repairError(c, store.ErrRepairConflict)
		return
	}
	if err := tableAlterScope(j, b, &o); err != nil {
		repairError(c, err)
		return
	}
	if blocker := tableAlterBlocker(j, o); blocker != "" {
		repairError(c, fmt.Errorf("%s", blocker))
		return
	}
	if err := validateAlterDraft(o.TableAlterPlan); err != nil {
		repairError(c, err)
		return
	}
	_, dst, err := resolveRepairConnections(c, j, b, false)
	if err != nil {
		repairError(c, err)
		return
	}
	if dst.DBType == "xugu" {
		if err = checkXuguRepairTarget(j, b, dst); err != nil {
			repairError(c, err)
			return
		}
	}
	a := &store.MigrationRepairAttempt{
		ID: uuid.NewString(), JobID: j.JobID, RequestID: req.RequestID, RequestHash: hash, ObjectID: o.ID,
		OwnerID: middleware.GetCurrentUserID(c), Kind: repair.TableAlterAttemptKind, Status: "running", Scope: migrationScope(dst, b.TargetSchema),
		SnapshotJSON: repairJSON(gin.H{"object": o, "binding": b}), UnitsJSON: repairJSON(o.TableAlterPlan.Units),
	}
	claimed, newAttempt, err := store.ClaimRepairAttempt(a, row.Version, b.Version)
	if err != nil {
		repairError(c, err)
		return
	}
	if !newAttempt {
		c.JSON(http.StatusAccepted, attemptResponse(claimed))
		return
	}
	response := attemptResponse(a)
	startRepairWorker(a, func(ctx context.Context) {
		w, err := newTableAlterWriter(ctx, dst, b.TargetSchema, target.ConnPoolConfig{}, j.SrcDBType)
		if err != nil {
			finishRepair(a, o, err)
			return
		}
		defer w.Close()
		expected := repair.AttemptUnits(o.TableAlterPlan.Units)
		units, err := executeTableAlter(ctx, w, o, expected, func(units []repair.Unit) error {
			return persistRepairProgress(a, o, units, nil)
		})
		committed := 0
		for _, unit := range units {
			if unit.Status == "succeeded" {
				committed++
			}
		}
		if err == nil && (len(units) != len(expected) || committed != len(units)) {
			err = fmt.Errorf("修改列类型后的执行状态无法核对")
			a.Status = "unknown"
		} else if err != nil && committed > 0 {
			a.Status = "unknown"
		}
		a.UnitsJSON = repairJSON(units)
		finishRepair(a, o, err)
	})
	c.JSON(http.StatusAccepted, response)
}
