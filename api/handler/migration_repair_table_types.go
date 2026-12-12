package handler

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"dbgold/datamigrate"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/store"
	"github.com/gin-gonic/gin"
)

type tableTypeRepairRequest struct {
	Version         int               `json:"version"`
	Operation       string            `json:"operation"`
	ColumnMapping   map[string]string `json:"column_mapping"`
	ColumnTypes     map[string]string `json:"column_types"`
	PlanFingerprint string            `json:"plan_fingerprint"`
}

var openTableTypeRepair = openRecovery
var checkTableTypeTargetAbsent = target.CheckRepairTableAbsent

const (
	tableTypeInventoryTimeout = 20 * time.Second
	tableTypeAlterTimeout     = 25 * time.Second
	tableTypeCreateTimeout    = 2 * time.Minute
)

type tableTypeStageError struct {
	stage string
	cause error
}

func (e tableTypeStageError) Error() string {
	if tableTypeTimedOut(e.cause) {
		return e.stage + "超时，请重试。"
	}
	return fmt.Sprintf("%s失败：%v", e.stage, e.cause)
}

func (e tableTypeStageError) Unwrap() error { return e.cause }

func tableTypeTimedOut(err error) bool {
	var networkError net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &networkError) && networkError.Timeout()
}

func tableTypeRepairError(c *gin.Context, err error) {
	if tableTypeTimedOut(err) {
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": err.Error()})
		return
	}
	repairError(c, err)
}

func tableTypeRepairBlocker(j *store.DataMigrationJob, o repair.Object) string {
	if nativeMySQLRepair(j, o) {
		return "MySQL 互迁只支持重试原始计划，不支持修改列类型"
	}
	if o.PGFamily || isPGFamilyPair(j.SrcDBType, j.DstDBType) {
		return "PG 内核互迁只支持原始计划重试，不支持修改列类型"
	}
	if j.Status == "running" {
		return "原迁移仍在运行"
	}
	if o.Kind != "table" && o.Kind != "tables" || !isSQLMigrationPair(j.SrcDBType, j.DstDBType) {
		return "当前记录没有可重新生成的表结构"
	}
	if strings.TrimSpace(o.TargetName) == "" || strings.TrimSpace(o.SourceName) == "" && strings.TrimSpace(o.SourceTable) == "" {
		return "缺少可核对的原源表或目标表名称"
	}
	if o.TableAlterPlan != nil && (o.TableAlterPlan.Status == "running" || o.TableAlterPlan.Status == "unknown") {
		return "目标列类型修改仍在执行或结果未知，请核对目标表结构"
	}
	switch o.Status {
	case "failed", "blocked", "draft", "cancelled", "rolled_back":
	default:
		return "仅支持建表失败且执行结果明确的对象"
	}
	if o.OriginalStatus == "succeeded" || o.DataStatus == "succeeded" || slicesContainUncertainManualUnits(o.Units) {
		return "表已创建或存在执行结果未知的步骤"
	}
	for _, u := range o.Units {
		if u.Status != "succeeded" || u.Destructive {
			continue
		}
		if o.TableTypePlan == nil && o.PartitionPlan == nil && o.Native == nil || committedRootTableCreate(o, u.SQL) {
			return "存在已提交的建表步骤，请核对目标表状态"
		}
	}
	return ""
}

func PreviewMigrationRepairTableTypes(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<20)
	j, b, row, o, ok := loadRepairObjectWithXuguDDL(c, true, true)
	if !ok {
		return
	}
	var req tableTypeRepairRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		repairError(c, err)
		return
	}
	if req.Version != row.Version {
		repairError(c, store.ErrRepairConflict)
		return
	}
	if req.Operation != "" && req.Operation != "create" && req.Operation != "alter" {
		repairError(c, fmt.Errorf("不支持的列类型修复操作"))
		return
	}
	timeout := tableTypeInventoryTimeout
	if len(req.ColumnTypes) > 0 {
		timeout = tableTypeCreateTimeout
		if req.Operation == "alter" {
			timeout = tableTypeAlterTimeout
		}
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
	defer cancel()
	if req.Operation == "alter" || req.Operation == "" && len(req.ColumnTypes) == 0 {
		info, alter, err := migrationTableAlterPlan(ctx, c, j, b, o, req)
		if err != nil {
			tableTypeRepairError(c, err)
			return
		}
		if info.Exists {
			units, fingerprint := []repair.Unit{}, ""
			if alter != nil {
				units = alter.Units
				fingerprint = alterPreviewFingerprint(j.JobID, o.ID, row.Version, alter)
			}
			c.JSON(http.StatusOK, gin.H{"version": row.Version, "operation": "alter", "columns": info.Columns, "units": units, "fingerprint": fingerprint, "blocker": info.Blocker})
			return
		}
		if req.Operation == "alter" {
			repairError(c, fmt.Errorf("目标表已不存在，请重新读取列定义"))
			return
		}
		if blocker := tableTypeRepairBlocker(j, o); blocker != "" {
			c.JSON(http.StatusOK, gin.H{"version": row.Version, "operation": "create", "columns": []repair.TableTypeColumn{}, "units": []repair.Unit{}, "fingerprint": "", "blocker": blocker})
			return
		}
	}
	plan, columns, err := migrationRepairTableTypePlan(ctx, c, j, b, row, o, req)
	if err != nil {
		tableTypeRepairError(c, err)
		return
	}
	units := []repair.Unit{}
	var fingerprint string
	if len(req.ColumnTypes) > 0 {
		units = plan.Units
		fingerprint = tableTypePreviewFingerprint(j.JobID, req.Version, b.Version, plan)
	}
	c.JSON(http.StatusOK, gin.H{"version": row.Version, "operation": "create", "columns": columns, "units": units, "fingerprint": fingerprint})
}

func migrationRepairTableTypePlan(ctx context.Context, c *gin.Context, j *store.DataMigrationJob, b *store.MigrationRepairBinding, row *store.MigrationRepairObject, o repair.Object, req tableTypeRepairRequest) (repair.Object, []repair.TableTypeColumn, error) {
	if req.Version != row.Version {
		return o, nil, store.ErrRepairConflict
	}
	if blocker := tableTypeRepairBlocker(j, o); blocker != "" {
		return o, nil, fmt.Errorf("%s", blocker)
	}
	if o.Schema != "" && o.Schema != b.TargetSchema {
		return o, nil, fmt.Errorf("修复目标 Schema 与原任务不一致")
	}
	cfg, err := recoveryConfig(b)
	if err != nil {
		return o, nil, err
	}
	if cfg.Content == "data_only" || len(cfg.Objects) != 0 || len(cfg.ViewNames) != 0 {
		return o, nil, fmt.Errorf("原任务没有迁移表结构")
	}
	if len(req.ColumnTypes) != 0 {
		var running int64
		if err = store.DB.WithContext(ctx).Model(&store.MigrationRepairAttempt{}).Where("job_id = ? AND status = ?", j.JobID, "running").Count(&running).Error; err != nil {
			return o, nil, err
		}
		if running != 0 {
			return o, nil, store.ErrRepairConflict
		}
	}
	src, dst, err := resolveRepairConnections(c, j, b, true)
	if err != nil {
		return o, nil, err
	}
	if sourceOverride(b, src.DBType) == "" {
		return o, nil, fmt.Errorf("请先核对并绑定原源库的数据库或 Schema")
	}
	if dst.DBType == "xugu" {
		if err = checkXuguRepairTarget(j, b, dst); err != nil {
			return o, nil, err
		}
	}
	o.Schema = b.TargetSchema
	r, w, err := openTableTypeRepair(ctx, src, dst, b)
	if err != nil {
		return o, nil, err
	}
	defer r.Close()
	defer w.Close()
	if len(req.ColumnTypes) > 0 {
		if err = checkTableTypeTargetAbsent(ctx, w, o); err != nil {
			return o, nil, tableTypeStageError{"核对目标表状态", err}
		}
	}
	plan, columns, err := datamigrate.PreviewRepairTableTypes(ctx, r, w, cfg, o, req.ColumnMapping, req.ColumnTypes)
	if tableTypeTimedOut(err) {
		stage := "读取源表列定义"
		if len(req.ColumnTypes) > 0 {
			stage = "生成建表 SQL"
		}
		return plan, columns, tableTypeStageError{stage, err}
	}
	if err != nil || len(req.ColumnTypes) == 0 {
		return plan, columns, err
	}
	if plan.TableTypePlan == nil {
		return o, nil, fmt.Errorf("建表修复计划缺少目标类型声明")
	}
	plan.TableTypePlan.BindingVersion = b.Version
	plan.ManualSQL, plan.DiagnosticOnly = false, false
	plan.Status, plan.RequiresReview = "draft", false
	plan.Verification, plan.ManualVerification = nil, nil
	if err = preserveTableTypeCommittedSteps(o, &plan); err != nil {
		return o, nil, err
	}
	if err = validateTableTypeRepairPlan(plan, j.DstDBType); err != nil {
		return o, nil, err
	}
	return plan, columns, nil
}

func saveMigrationRepairTableTypes(c *gin.Context, j *store.DataMigrationJob, b *store.MigrationRepairBinding, row *store.MigrationRepairObject, o repair.Object, req tableTypeRepairRequest) {
	if req.PlanFingerprint == "" || len(req.ColumnTypes) == 0 {
		repairError(c, fmt.Errorf("请先生成并核对建表 SQL"))
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), tableTypeCreateTimeout)
	defer cancel()
	plan, _, err := migrationRepairTableTypePlan(ctx, c, j, b, row, o, req)
	if err != nil {
		tableTypeRepairError(c, err)
		return
	}
	if tableTypePreviewFingerprint(j.JobID, req.Version, b.Version, plan) != req.PlanFingerprint {
		repairError(c, store.ErrRepairConflict)
		return
	}
	if o.ManualSQL {
		plan.TableTypeManualDraft = &repair.TableTypeManualDraft{Units: o.Units, ColumnMapping: o.ColumnMapping}
	}
	plan.Error = o.Error
	if err = store.SaveMigrationRepairObjectWithBinding(j.JobID, row.ObjectID, row.Version, b.Version, repairJSON(plan)); err != nil {
		repairError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"object": repairObjectResponse(j, plan), "version": row.Version + 1})
}

var plainTableCreate = regexp.MustCompile(`(?i)^CREATE\s+TABLE\s+`)
var conditionalTableCreate = regexp.MustCompile(`(?i)^CREATE\s+TABLE\s+IF\s+NOT\s+EXISTS\b`)
var destructiveTableTypeStep = regexp.MustCompile(`(?i)^(DROP|TRUNCATE|DELETE|INSERT|UPDATE|MERGE|REPLACE)\b`)

func rootTableCreate(o repair.Object, sql string) bool {
	sql = trimRepairComments(sql)
	if conditionalTableCreate.MatchString(sql) {
		return false
	}
	kind, parts, tail, err := repairHead(sql)
	return plainTableCreate.MatchString(sql) && err == nil && kind == "table" && len(parts) == 2 && parts[0] == o.Schema && parts[1] == o.TargetName && strings.HasPrefix(strings.TrimSpace(tail), "(")
}

func committedRootTableCreate(o repair.Object, sql string) bool {
	sql = trimRepairComments(sql)
	if !plainTableCreate.MatchString(sql) {
		return false
	}
	kind, parts, _, err := repairHead(sql)
	if err != nil || kind != "table" {
		return false
	}
	schema, name, err := qualifiedRepairIdentity(parts, o.Schema)
	return err == nil && schema == o.Schema && name == o.TargetName
}

func preserveTableTypeCommittedSteps(prior repair.Object, plan *repair.Object) error {
	for _, old := range prior.Units {
		if old.Status != "succeeded" || old.Destructive {
			continue
		}
		index := slices.IndexFunc(plan.Units, func(unit repair.Unit) bool { return unit.SQL == old.SQL })
		if index < 0 {
			return fmt.Errorf("建表方案中的已提交步骤已变化，请核对目标对象状态")
		}
		plan.Units[index].Status, plan.Units[index].Selected = "succeeded", false
	}
	return nil
}

func validateTableTypeRepairPlan(o repair.Object, dbType string) error {
	if o.TableTypePlan == nil || o.TableTypePlan.SourceFingerprint == "" || len(o.TableTypePlan.ColumnTypes) == 0 || len(o.TableTypePlan.TargetTypes) == 0 || o.ManualSQL || o.DiagnosticOnly || o.RequiresReview {
		return fmt.Errorf("缺少完整的目标列类型修复计划")
	}
	if err := validateRepairUnitSelection(o.Units); err != nil {
		return err
	}
	roots := 0
	for _, u := range o.Units {
		if u.Status == "succeeded" && u.Selected || u.Selected && (u.Destructive || destructiveTableTypeStep.MatchString(trimRepairComments(u.SQL))) {
			return fmt.Errorf("建表计划必须排除已提交或破坏性的执行步骤")
		}
		if u.Selected && rootTableCreate(o, u.SQL) {
			roots++
		}
	}
	if roots != 1 {
		return fmt.Errorf("计划需要一条限定了原目标 Schema 和表名的 CREATE TABLE")
	}
	if dbType == "xugu" {
		return target.ValidateXuguManualRepair(o, o.Units)
	}
	return validateRepairObjectScope(o, o.Units, dbType)
}

func tableTypePreviewFingerprint(jobID string, version, bindingVersion int, o repair.Object) string {
	return repair.Hash([]any{jobID, version, bindingVersion, o.ID, o.Schema, o.TargetName, o.ColumnMapping, o.TableTypePlan, o.Units})
}

func recheckRepairTableTypePlan(ctx context.Context, src, dst *store.Connection, b *store.MigrationRepairBinding, w target.Writer, o repair.Object) error {
	if err := checkTableTypeTargetAbsent(ctx, w, o); err != nil {
		return err
	}
	cfg, err := recoveryConfig(b)
	if err != nil {
		return err
	}
	r, err := buildSrcReaderContext(ctx, src, sourceOverride(b, src.DBType), source.ConnPoolConfig{}, dst.DBType)
	if err != nil {
		return err
	}
	defer r.Close()
	current, _, err := datamigrate.PreviewRepairTableTypes(ctx, r, w, cfg, o, o.ColumnMapping, o.TableTypePlan.ColumnTypes)
	if err != nil {
		return err
	}
	if current.TableTypePlan == nil || current.TableTypePlan.SourceFingerprint != o.TableTypePlan.SourceFingerprint || !slices.EqualFunc(current.Units, o.Units, func(a, b repair.Unit) bool { return a.SQL == b.SQL && a.Destructive == b.Destructive }) {
		return fmt.Errorf("建表计划或源表结构发生变化，请重新生成并核对 SQL")
	}
	return nil
}
