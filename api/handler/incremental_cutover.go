package handler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"slices"
	"sync"
	"time"

	"dbgold/datamigrate/cdc"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Serialize control requests for a task without holding the registry mutex
// while sampling MySQL or inspecting the target.
var controlLocks [127]sync.Mutex

func lockControl(id string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	m := &controlLocks[h.Sum32()%uint32(len(controlLocks))]
	m.Lock()
	return m.Unlock
}

const tableScope = "tables"

type cutoverRequest struct {
	ScopeHash string `json:"scope_hash"`
	Scope     string `json:"cutover_scope"`
	Round     string `json:"cutover_round"`
	Preview   bool   `json:"preview"`
}

func decodeCutover(c *gin.Context) (cutoverRequest, error) {
	var req cutoverRequest
	if c.Request.Body != nil {
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			return req, fmt.Errorf("切换请求格式无效")
		}
	}
	if req.Scope != "" && req.Scope != "instance" && req.Scope != tableScope {
		return req, fmt.Errorf("未知停写范围，必须为 instance 或 tables")
	}
	return req, nil
}

func cutoverBoundary(j *store.IncrementalMigrationJob) cdc.Position {
	return cdc.Position{File: j.CutoverFile, Pos: j.CutoverPos, GTID: j.CutoverGTID}
}

func cutoverConfig(ctx context.Context, j *store.IncrementalMigrationJob, src, dst *store.Connection, prepared bool) (cdc.Config, error) {
	cfg := configFromIncremental(j, src, dst)
	cfg.RequireExistingCheckpoint = true
	if err := checkIncrementalEndpoints(j, src, dst); err != nil {
		return cfg, err
	}
	if err := checkIncrementalTargetOwner(ctx, cfg); err != nil {
		return cfg, err
	}
	record, exists, err := cdc.LoadTargetBootstrapRecord(ctx, cfg)
	if err != nil {
		return cfg, err
	}
	if !exists || record.State != "completed" {
		return cfg, fmt.Errorf("目标检查点未就绪")
	}
	if prepared && !cdc.PositionReached(record.Position, cutoverBoundary(j)) {
		return cfg, fmt.Errorf("目标检查点尚未到达切换边界")
	}
	if prepared && j.CutoverScope == tableScope && !cdc.PositionReached(cutoverBoundary(j), record.Position) {
		return cfg, fmt.Errorf("目标检查点越过固定边界，禁止表级切换")
	}
	if j.CutoverScope == tableScope && (cfg.SourceUUID == "" || len(record.EffectiveTables) == 0) {
		return cfg, fmt.Errorf("指定表切换需要可信的源实例和有效表清单")
	}
	if record.ManifestHash != j.ManifestHash || !slices.Equal(record.EffectiveTables, cfg.TableNames) ||
		(cfg.SourceSchema.Hash != "" && record.SourceSchema.Hash != cfg.SourceSchema.Hash) ||
		(prepared && j.CutoverSchemaHash != "" && record.SourceSchema.Hash != j.CutoverSchemaHash) {
		return cfg, fmt.Errorf("目标检查点的有效表、排除范围或源结构已改变，请重新核对")
	}
	if _, err = record.SourceSchema.TableInfos(cfg.SourceDatabase, record.EffectiveTables); err != nil {
		return cfg, err
	}
	cfg.SourceSchema = record.SourceSchema
	cfg.TableNames = record.EffectiveTables
	return cfg, nil
}

// Bind the operator's preview to this job, mode and its dependency list.
// The manifest and source schema already cover exclusions and table structure.
func cutoverScopeHash(j *store.IncrementalMigrationJob, cfg cdc.Config, dependencies []string) string {
	payload, _ := json.Marshal([]any{j.JobID, j.CutoverScope, cfg.SourceUUID, cfg.SourceSchema.Hash, j.ManifestHash, cfg.TableNames, dependencies})
	return fmt.Sprintf("%x", sha256.Sum256(payload))
}

func PrepareIncrementalCutover(c *gin.Context) {
	defer lockControl(c.Param("jobID"))()
	j, ok := ownedIncremental(c)
	if !ok {
		return
	}
	req, err := decodeCutover(c)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if (j.Status != "running" && j.Status != "catching_up") || !cdc.Registry.Running(j.JobID) {
		c.JSON(409, gin.H{"error": "任务当前未运行，不能准备切换"})
		return
	}
	src, err := store.GetConnection(j.SrcConnID)
	if err != nil {
		c.JSON(400, gin.H{"error": "源连接已删除"})
		return
	}
	dst, err := store.GetConnection(j.DstConnID)
	if err != nil {
		c.JSON(400, gin.H{"error": "目标连接已删除"})
		return
	}
	// Bodyless legacy requests keep instance-level confirmation semantics.
	j.CutoverScope = "instance"
	j.CutoverRound = ""
	if req.Scope != "" {
		j.CutoverScope = req.Scope
		j.CutoverRound = uuid.NewString()
	}
	ctx := c.Request.Context()
	cfg, err := cutoverConfig(ctx, j, src, dst, false)
	if err != nil {
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	var dependencies []string
	if req.Scope == tableScope {
		dependencies, err = cdc.TableCutoverDependencies(ctx, cfg)
		if err != nil {
			c.JSON(409, gin.H{"error": err.Error()})
			return
		}
	}
	scopeHash := cutoverScopeHash(j, cfg, dependencies)
	if !req.Preview && (req.Scope != "" || req.ScopeHash != "") && req.ScopeHash != scopeHash {
		c.JSON(409, gin.H{"error": "缺少有效的停写范围预览，请重新核对有效表、关联表及结构"})
		return
	}
	if req.Preview {
		var excluded []cdc.BootstrapIssue
		_ = json.Unmarshal([]byte(j.ExcludedJSON), &excluded)
		names := make([]string, 0, len(excluded))
		for _, issue := range excluded {
			names = append(names, issue.Table)
		}
		c.JSON(200, gin.H{"scope_hash": scopeHash, "effective_tables": cfg.TableNames, "excluded_tables": names, "dependencies": dependencies})
		return
	}
	db, err := cdc.OpenSource(cfg.SourceDSN)
	if err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	defer db.Close()
	if err = cdc.CheckSourceIdentity(ctx, db, cfg.SourceUUID); err != nil {
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	// Do not allow a new commit between sampling and publishing the boundary.
	defer cdc.Registry.LockApply(j.JobID)()
	boundary, err := cdc.CurrentPosition(ctx, db)
	if err != nil {
		c.JSON(502, gin.H{"error": "读取最终位点失败: " + err.Error()})
		return
	}
	if boundary.File == "" || boundary.Pos < 4 {
		c.JSON(502, gin.H{"error": "最终物理位点缺失或无效"})
		return
	}

	deps, _ := json.Marshal(dependencies)
	summary := "已锁定最终位点，源实例和目标库必须继续停写"
	if req.Scope == tableScope {
		summary = "已锁定切换位点，请保持有效表、关联写入和目标表停写至切流完成"
	}
	fields := map[string]any{
		"status": "cutting_over", "phase": "cutting_over", "summary": summary, "caught_up": false,
		"cutover_scope": j.CutoverScope, "cutover_round": j.CutoverRound,
		"cutover_schema_hash": cfg.SourceSchema.Hash, "cutover_dependencies": string(deps),
		"cutover_file": boundary.File, "cutover_position": boundary.Pos, "cutover_gtid": boundary.GTID,
		"validation_state": "pending", "content_validation_state": "pending", "validation_json": "",
		"verified_at": nil, "verified_file": "", "verified_position": 0,
	}
	updated, err := store.UpdateIncrementalJobIfStatus(j.JobID, []string{"running", "catching_up"}, fields)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if !updated {
		c.JSON(409, gin.H{"error": "任务状态已变化，请刷新后重试"})
		return
	}
	if !cdc.Registry.RequestCutover(j.JobID, boundary) {
		_, _ = store.UpdateCutoverRound(j, []string{"cutting_over"}, clearCutover(j.Status, j.Phase, "登记切换失败，请刷新任务"))
		c.JSON(409, gin.H{"error": "任务已退出，请刷新后重试"})
		return
	}
	c.JSON(200, gin.H{"message": "已锁定切换边界，正在追赶", "boundary": boundary, "cutover_round": j.CutoverRound, "cutover_scope": j.CutoverScope, "dependencies": dependencies})
}

func clearCutover(status, phase, summary string) map[string]any {
	return map[string]any{
		"status": status, "phase": phase, "summary": summary, "last_error": "", "caught_up": false,
		"cutover_scope": "instance", "cutover_round": "", "cutover_schema_hash": "", "cutover_dependencies": "",
		"cutover_file": "", "cutover_position": 0, "cutover_gtid": "",
		"verified_at": nil, "verified_file": "", "verified_position": 0,
		"validation_state": "", "validation_json": "", "content_validation_state": "",
	}
}

func verifyCutover(ctx context.Context, j *store.IncrementalMigrationJob, cfg cdc.Config, from cdc.Position) (cdc.Position, error) {
	if j.CutoverScope == tableScope {
		return cdc.VerifyTableCutover(ctx, cfg, from)
	}
	db, err := cdc.OpenSource(cfg.SourceDSN)
	if err != nil {
		return cdc.Position{}, err
	}
	defer db.Close()
	if err = cdc.CheckSourceIdentity(ctx, db, cfg.SourceUUID); err != nil {
		return cdc.Position{}, err
	}

	head, err := cdc.CurrentPosition(ctx, db)
	if err != nil {
		return head, err
	}
	if !cdc.PositionEquivalent(head, from) {
		return head, fmt.Errorf("锁定边界后源库又产生了新事务，禁止完成切换，请取消切换、恢复同步后重新停写")
	}
	return head, nil
}

func verifiedFields(head cdc.Position) map[string]any {
	return map[string]any{"verified_file": head.File, "verified_position": head.Pos, "verified_at": time.Now()}
}

func verifyAndSave(ctx context.Context, j *store.IncrementalMigrationJob, cfg cdc.Config) error {
	head, err := verifyCutover(ctx, j, cfg, cutoverBoundary(j))
	if err != nil {
		return err
	}
	ok, err := store.UpdateCutoverRound(j, []string{"validating"}, verifiedFields(head))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("切换请求已失效")
	}
	return nil
}

// A periodic independent reader advances only the verification cursor. The
// final approval always rechecks from the original physical boundary.
var cutoverWatches sync.Map // round -> chan struct{}

func stopCutoverWatch(round string) {
	if round == "" {
		return
	}
	if ch, ok := cutoverWatches.LoadAndDelete(round); ok {
		close(ch.(chan struct{}))
	}
}

func watchTableCutover(j *store.IncrementalMigrationJob, cfg cdc.Config, stop <-chan struct{}) {
	defer stopCutoverWatch(j.CutoverRound)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	from := cutoverBoundary(j)
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		unlock := lockControl(j.JobID)
		select {
		case <-stop:
			unlock()
			return
		default:
		}
		current, err := store.GetIncrementalJob(j.JobID)
		if err != nil || current.CutoverRound != j.CutoverRound || !readyForConfirmation(current) {
			unlock()
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		head, err := verifyCutover(ctx, current, cfg, from)
		cancel()
		if err != nil {
			blockTableCutover(current, err)
			unlock()
			return
		}
		ok, err := store.UpdateCutoverRound(current, []string{current.Status}, verifiedFields(head))
		unlock()
		if err != nil || !ok {
			return
		}
		from = head
	}
}

func readyForConfirmation(j *store.IncrementalMigrationJob) bool {
	return j.Status == "ready_to_cutover" || j.Status == "ready_with_warnings"
}

func blockTableCutover(j *store.IncrementalMigrationJob, err error) {
	if j.CutoverScope != tableScope {
		return
	}
	stopCutoverWatch(j.CutoverRound)
	_, _ = store.UpdateCutoverRound(j, []string{j.Status}, map[string]any{"status": "cutover_blocked", "phase": "validation_failed", "validation_state": "failed", "last_error": err.Error(), "summary": err.Error(), "caught_up": false})
}

// The control lock protects worker creation and cancellation. A worker never
// acquires that lock, so cancellation can join it without a lock cycle.
type validationWorker struct {
	cancel context.CancelFunc
	done   chan struct{}
}

var validationWorkers sync.Map

func saveValidation(j *store.IncrementalMigrationJob, fields map[string]any) error {
	ok, err := store.UpdateCutoverRound(j, []string{"validating"}, fields)
	if err != nil {
		return err
	}
	if !ok {
		return context.Canceled
	}
	return nil
}
