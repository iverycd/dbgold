package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"dbgold/datamigrate"
	"dbgold/datamigrate/cdc"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/middleware"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type incrementalRequest struct {
	SrcConnID           uint     `json:"src_conn_id" binding:"required"`
	DstConnID           uint     `json:"dst_conn_id" binding:"required"`
	SrcDatabase         string   `json:"src_database" binding:"required"`
	TargetSchema        string   `json:"target_schema" binding:"required"`
	StartMode           string   `json:"start_mode" binding:"required,oneof=full_then_cdc incremental_only"`
	PositionMode        string   `json:"position_mode" binding:"omitempty,oneof=auto gtid file"`
	StartGTID           string   `json:"start_gtid"`
	StartFile           string   `json:"start_file"`
	StartPosition       uint32   `json:"start_position"`
	ServerID            uint32   `json:"server_id"`
	MigrateMode         string   `json:"migrate_mode" binding:"required,oneof=all include exclude"`
	TableFilter         string   `json:"table_filter"`
	ExcludedTables      []string `json:"excluded_tables"`
	LowerCaseNames      bool     `json:"lower_case_names"`
	BootstrapPolicy     string   `json:"bootstrap_failure_policy" binding:"omitempty,oneof=review_and_exclude fail_all"`
	KeylessChangePolicy string   `json:"keyless_change_policy" binding:"omitempty,oneof=full_row_match"`
}

var incrementalStartMu sync.Mutex
var errIncrementalTargetInUse = errors.New("该目标连接和 Schema 已有未终止的增量任务；请先恢复或放弃原任务，避免并发删表/写入")

var incrementalTargetTypes = map[string]bool{
	"postgres": true,
	"gaussdb":  true,
	"highgo":   true,
	"vastbase": true,
	"gbase":    true,
	"kingbase": true,
	"seabox":   true,
	"dameng":   true,
}

func isSupportedIncrementalTarget(dbType string) bool {
	return incrementalTargetTypes[dbType]
}

func incrementalTargetSchema(dbType, schema string) string {
	if dbType == "dameng" {
		return strings.ToUpper(schema)
	}
	return schema
}

func incrementalConfig(req incrementalRequest, jobID string, src, dst *store.Connection) cdc.Config {
	srcCopy := *src
	srcCopy.Database = req.SrcDatabase
	return cdc.Config{JobID: jobID, SourceDSN: buildDSN(&srcCopy), SourceHost: src.Host, SourcePort: uint16(src.Port), SourceUser: src.Username,
		SourcePassword: src.Password, SourceDatabase: req.SrcDatabase, TargetDSN: buildDSN(dst), TargetDBType: dst.DBType, TargetSchema: incrementalTargetSchema(dst.DBType, req.TargetSchema),
		Mode: req.MigrateMode, Filter: req.TableFilter, RequestedExclusions: req.ExcludedTables, LowerCaseNames: req.LowerCaseNames, ServerID: req.ServerID,
		Start: cdc.Position{File: req.StartFile, Pos: req.StartPosition, GTID: req.StartGTID}, KeylessChangePolicy: "full_row_match"}
}

func validateIncrementalConnections(c *gin.Context, req incrementalRequest) (*store.Connection, *store.Connection, bool) {
	src, e := store.GetConnectionOwned(req.SrcConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if e != nil || src.DBType != "mysql" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "增量迁移源库必须是可访问的 MySQL 连接"})
		return nil, nil, false
	}
	dst, e := store.GetConnectionOwned(req.DstConnID, middleware.GetCurrentUserID(c), middleware.IsAdmin(c))
	if e != nil || !isSupportedIncrementalTarget(dst.DBType) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "增量迁移目标库必须是可访问的 PostgreSQL、GaussDB、HighGo、Vastbase、GBase（PG兼容）、Kingbase、SeaBox 或达梦连接"})
		return nil, nil, false
	}
	return src, dst, true
}

func PreflightIncremental(c *gin.Context) {
	var req incrementalRequest
	if e := c.ShouldBindJSON(&req); e != nil {
		c.JSON(400, gin.H{"error": e.Error()})
		return
	}
	if err := normalizeIncrementalStart(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	src, dst, ok := validateIncrementalConnections(c, req)
	if !ok {
		return
	}
	cfg := incrementalConfig(req, "preflight", src, dst)
	c.JSON(200, cdc.Preflight(c.Request.Context(), cfg, req.StartMode == "incremental_only"))
}

func StartIncremental(c *gin.Context) {
	var req incrementalRequest
	if e := c.ShouldBindJSON(&req); e != nil {
		c.JSON(400, gin.H{"error": e.Error()})
		return
	}
	if err := normalizeIncrementalStart(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	src, dst, ok := validateIncrementalConnections(c, req)
	if !ok {
		return
	}
	req.TargetSchema = incrementalTargetSchema(dst.DBType, req.TargetSchema)
	jobID := uuid.NewString()
	if req.ServerID == 0 {
		h := fnv.New32a()
		_, _ = h.Write([]byte(jobID))
		req.ServerID = 1000 + h.Sum32()%4000000000
	}
	if req.BootstrapPolicy == "" {
		req.BootstrapPolicy = "fail_all"
	}
	if req.KeylessChangePolicy == "" {
		req.KeylessChangePolicy = "full_row_match"
	}
	cfg := incrementalConfig(req, jobID, src, dst)
	pf := cdc.Preflight(c.Request.Context(), cfg, req.StartMode == "incremental_only")
	if !pf.OK {
		c.JSON(400, gin.H{"error": "增量迁移预检未通过", "preflight": pf})
		return
	}
	if req.StartMode == "full_then_cdc" {
		if strings.EqualFold(pf.GTIDMode, "ON") {
			req.PositionMode = "gtid"
		} else {
			req.PositionMode = "file"
		}
	} else if req.StartGTID != "" {
		req.PositionMode = "gtid"
	} else {
		req.PositionMode = "file"
	}
	locatorStrategies := cdc.LocatorStrategiesFromTables(pf.Tables)
	locatorJSON, _ := json.Marshal(locatorStrategies)
	primaryCount, uniqueCount, fullRowCount := locatorStrategyCounts(locatorStrategies)
	var scopeRecord cdc.BootstrapRecord
	if req.StartMode == "incremental_only" {
		scopeRecord = cdc.BootstrapRecord{State: "completed", Position: cfg.Start, EffectiveTables: make([]string, 0, len(pf.Tables)),
			LocatorStrategyVersion: cdc.LocatorStrategyVersion, LocatorStrategies: locatorStrategies}
		for _, table := range pf.Tables {
			scopeRecord.EffectiveTables = append(scopeRecord.EffectiveTables, table.Name)
		}
		for _, table := range pf.ExcludedTables {
			scopeRecord.ExcludedTables = append(scopeRecord.ExcludedTables, cdc.BootstrapIssue{Table: table.SourceTable, Stage: "target_missing", Error: fmt.Sprintf("目标表不存在: %s.%s", table.TargetSchema, table.TargetTable)})
		}
		scopeRecord.ManifestHash = cdc.HashBootstrapManifest(scopeRecord)
	}
	effectiveJSON, excludedJSON := "", ""
	if req.StartMode == "incremental_only" {
		effectiveBytes, _ := json.Marshal(scopeRecord.EffectiveTables)
		excludedBytes, _ := json.Marshal(scopeRecord.ExcludedTables)
		effectiveJSON, excludedJSON = string(effectiveBytes), string(excludedBytes)
	}
	j := &store.IncrementalMigrationJob{OwnerID: middleware.GetCurrentUserID(c), JobID: jobID, SrcConnID: req.SrcConnID, DstConnID: req.DstConnID,
		SrcDBType: src.DBType, DstDBType: dst.DBType, SrcDatabase: req.SrcDatabase, TargetSchema: req.TargetSchema,
		SrcConnName: src.Name, SrcConnHost: src.Host, SrcConnPort: src.Port, SrcConnDatabase: req.SrcDatabase, SrcConnUsername: src.Username,
		DstConnName: dst.Name, DstConnHost: dst.Host, DstConnPort: dst.Port, DstConnDatabase: dst.Database, DstConnUsername: dst.Username,
		StartMode: req.StartMode, PositionMode: req.PositionMode, StartGTID: req.StartGTID,
		StartFile: req.StartFile, StartPosition: req.StartPosition, ServerID: req.ServerID, MigrateMode: req.MigrateMode, TableFilter: req.TableFilter,
		LowerCaseNames: req.LowerCaseNames, BootstrapPolicy: req.BootstrapPolicy, KeylessChangePolicy: req.KeylessChangePolicy,
		LocatorStrategyVersion: cdc.LocatorStrategyVersion, LocatorStrategiesJSON: string(locatorJSON), PrimaryLocatorCount: primaryCount,
		UniqueLocatorCount: uniqueCount, FullRowLocatorCount: fullRowCount, BootstrapState: "pending", Status: "initializing", Phase: "initializing",
		EffectiveJSON: effectiveJSON, ExcludedJSON: excludedJSON, EffectiveCount: len(scopeRecord.EffectiveTables), ExcludedCount: len(scopeRecord.ExcludedTables), ManifestHash: scopeRecord.ManifestHash}
	j.SourceSchemaVersion = cdc.SourceSchemaVersion
	j.SourceUUID = pf.SourceUUID
	j.BinlogDoDB, j.BinlogIgnoreDB, j.BinlogRetentionSecs = pf.BinlogDoDB, pf.BinlogIgnoreDB, pf.RetentionSecs
	if j.StartMode == "incremental_only" {
		j.Phase = "checking_history"
		j.Summary = "正在核验增量起点和历史 binlog"
	}
	j.CheckpointManaged = true
	if e := createIncrementalAfterPreflight(j, src, dst, func() {
		if len(scopeRecord.ExcludedTables) > 0 {
			names := make([]string, 0, len(scopeRecord.ExcludedTables))
			for _, issue := range scopeRecord.ExcludedTables {
				names = append(names, issue.Table)
			}
			appendIncrementalLifecycleLog(jobID, "preflight", "warn", fmt.Sprintf("用户确认排除 %d 张缺失目标表: %s", len(names), strings.Join(names, ", ")))
		}
		startIncrementalRunner(j, src, dst, true)
	}); e != nil {
		switch {
		case errors.Is(e, store.ErrConnectionChanged):
			c.JSON(http.StatusConflict, gin.H{"error": "预检期间连接配置已变化，请刷新后重新预检"})
		case errors.Is(e, errIncrementalTargetInUse):
			c.JSON(http.StatusConflict, gin.H{"error": e.Error()})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": e.Error()})
		}
		return
	}
	c.JSON(200, gin.H{"job_id": jobID, "preflight": pf})
}

func createIncrementalAfterPreflight(j *store.IncrementalMigrationJob, src, dst *store.Connection, launch func()) error {
	incrementalStartMu.Lock()
	defer incrementalStartMu.Unlock()
	// The DM writer addresses the uppercase physical schema. Persist that same
	// spelling before checking occupancy so case variants cannot bypass the lock.
	j.TargetSchema = incrementalTargetSchema(dst.DBType, j.TargetSchema)
	if err := store.CheckConnectionSnapshots(src, dst); err != nil {
		return err
	}
	if exists, err := store.HasOpenIncrementalTarget(j.DstConnID, j.TargetSchema); err != nil {
		return err
	} else if exists {
		return errIncrementalTargetInUse
	}
	if err := store.CreateIncrementalJob(j); err != nil {
		return err
	}
	if j.CheckpointManaged {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := claimIncrementalTarget(ctx, configFromIncremental(j, src, dst)); err != nil {
			now := time.Now()
			stopErr := store.UpdateIncrementalJob(j.JobID, map[string]any{
				"status": "aborted", "phase": "aborted", "finished_at": &now,
				"summary": "未能占用目标 Schema", "last_error": err.Error(),
			})
			return errors.Join(err, stopErr)
		}
	}
	// Registration is synchronous; the runner's network work is asynchronous.
	// Abort must not observe a persisted task before it is in the registry.
	launch()
	return nil
}

func launchIncremental(j *store.IncrementalMigrationJob, src, dst *store.Connection) {
	startIncrementalRunner(j, src, dst, false)
}

func startIncrementalRunner(j *store.IncrementalMigrationJob, src, dst *store.Connection, fresh bool) {
	ctx, err := cdc.Registry.Register(j.JobID)
	if err != nil {
		return
	}
	// Only a live PrepareIncrementalCutover may arm the applier. A stored
	// boundary can belong to a round interrupted by a conflict or restart.
	go func() {
		ctx, finishMetrics := datamigrate.TrackMetrics(ctx, j.JobID, j.OwnerID, "incremental")
		var runErr error
		if fresh && j.StartMode == "incremental_only" {
			runErr = checkIncrementalHistory(ctx, j, src, dst)
		}
		if j.StartMode == "full_then_cdc" && !j.BootstrapDone {
			datamigrate.MetricsFromContext(ctx).SetStage("snapshot")
			cfg := configFromIncremental(j, src, dst)
			if record, ok, e := cdc.LoadTargetBootstrapRecord(ctx, cfg); e != nil {
				runErr = fmt.Errorf("读取目标 checkpoint 失败，已禁止重新全量: %w", e)
			} else if ok && record.State == "completed" {
				runErr = applyCompletedBootstrapRecord(j, record)
			} else if ok && record.State == "review_pending" {
				runErr = applyReviewBootstrapRecord(j, record)
				if runErr == nil {
					runErr = cdc.ErrBootstrapReview
				}
			} else if ok {
				runErr = fmt.Errorf("全量 checkpoint 状态为 %s，不能安全恢复或自动重跑", record.State)
			} else if fresh {
				runErr = runIncrementalBootstrap(ctx, j, src, dst)
			} else {
				runErr = cdc.ErrCheckpointMissing
			}
		}
		if runErr == nil && ctx.Err() == nil {
			runErr = runCDCFromStart(ctx, j, src, dst, fresh && j.StartMode == "incremental_only")
		}
		// Publish before Remove allows a resume to reuse the same job ID.
		finishMetrics()
		defer lockControl(j.JobID)()
		action := cdc.Registry.Remove(j.JobID)
		if action == "" && errors.Is(runErr, cdc.ErrCutoverReady) {
			fresh, loadErr := store.GetIncrementalJob(j.JobID)
			if loadErr != nil {
				return
			}
			if fresh.CutoverFile == "" && fresh.CutoverGTID == "" {
				// A concurrent cancel-cutover may win just as the runner reaches
				// the old boundary. Continue from the authoritative checkpoint
				// instead of publishing a stale validation result.
				launchIncremental(fresh, src, dst)
				return
			}
			finishIncrementalCutover(fresh, src, dst)
			return
		}
		if action != "abort" && errors.Is(runErr, cdc.ErrDDLPause) {
			return
		}
		if action != "abort" && errors.Is(runErr, cdc.ErrBootstrapReview) {
			// The operator may accept the review while this goroutine drains its log.
			if current, err := store.GetIncrementalJob(j.JobID); err == nil && current.BootstrapDone && current.Status == "catching_up" {
				launchIncremental(current, src, dst)
			}
			return
		}
		if action != "abort" && errors.Is(runErr, cdc.ErrRowConflict) {
			return
		}
		if action == "pause" {
			_ = store.UpdateIncrementalJob(j.JobID, map[string]any{"status": "paused_manual", "phase": "paused", "summary": "用户已暂停"})
			return
		}
		if action == "stop" {
			cfg := configFromIncremental(j, src, dst)
			_ = cdc.SyncSequences(context.Background(), cfg)
			now := time.Now()
			if err := store.UpdateIncrementalJob(j.JobID, map[string]any{"status": "stopped", "phase": "stopped", "summary": "用户已停止", "finished_at": &now}); err == nil {
				releaseIncrementalTarget(ctx, j, src, dst)
			}
			return
		}
		if action == "abort" {
			if j.StartMode == "full_then_cdc" && !j.BootstrapDone {
				_ = cdc.AbortTargetBootstrap(context.Background(), configFromIncremental(j, src, dst))
			}
			now := time.Now()
			if err := store.UpdateIncrementalJob(j.JobID, map[string]any{"status": "aborted", "phase": "aborted", "bootstrap_state": "aborted", "summary": "任务已放弃", "finished_at": &now}); err == nil {
				releaseIncrementalTarget(ctx, j, src, dst)
			}
			if j.StartMode == "full_then_cdc" && !j.BootstrapDone {
				appendIncrementalLifecycleLog(j.JobID, "snapshot_init", "warn", "用户已放弃未完成的全量任务")
			}
			return
		}
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			appendIncrementalLifecycleLog(j.JobID, "cdc", "error", runErr.Error())
			_, _ = store.UpdateIncrementalJobIfStatus(j.JobID, []string{"initializing", "running", "catching_up", "reconnecting", "cutting_over", "validating", "snapshot", "pausing"}, map[string]any{"status": "failed", "phase": "failed", "last_error": runErr.Error(), "summary": runErr.Error(), "caught_up": false, "buffered_bytes": 0})
		}
	}()
}

func finishIncrementalCutover(j *store.IncrementalMigrationJob, src, dst *store.Connection) {
	claimed, claimErr := store.UpdateCutoverRound(j, []string{"cutting_over"}, map[string]any{"status": "validating", "phase": "validating", "validation_state": "running", "summary": "已到达切换边界，正在校验行数"})
	if claimErr != nil {
		return
	}
	if !claimed {
		fresh, e := store.GetIncrementalJob(j.JobID)
		if e == nil && fresh.Status == "running" && !cdc.Registry.Running(j.JobID) {
			launchIncremental(fresh, src, dst)
		}
		return
	}
	base, cancel := context.WithCancel(context.Background())
	worker := &validationWorker{cancel: cancel, done: make(chan struct{})}
	validationWorkers.Store(j.JobID, worker)
	go func() {
		defer close(worker.done)
		defer validationWorkers.CompareAndDelete(j.JobID, worker)
		defer cancel()
		validateIncrementalCutover(base, j, src, dst)
	}()
}

func validateIncrementalCutover(base context.Context, j *store.IncrementalMigrationJob, src, dst *store.Connection) {
	ctx, cancel := context.WithTimeout(base, 6*time.Hour)
	defer cancel()
	block := func(state, message string) {
		_, _ = store.UpdateCutoverRound(j, []string{"validating"}, map[string]any{"status": "cutover_blocked", "phase": "validation_failed", "validation_state": state, "last_error": message, "summary": message})
	}
	cfg, e := cutoverConfig(ctx, j, src, dst, true)
	if e != nil {
		block("failed", e.Error())
		return
	}
	if e = verifyAndSave(ctx, j, cfg); e != nil {
		block("failed", e.Error())
		return
	}
	counts, match, e := cdc.ValidateCounts(ctx, cfg)
	payload, _ := json.Marshal(counts)
	if saveErr := saveValidation(j, map[string]any{"validation_json": string(payload)}); e != nil || saveErr != nil {
		block("failed", "行数校验失败: "+errors.Join(e, saveErr).Error())
		return
	}
	if !match {
		block("mismatch", "源库和目标库行数不一致，禁止完成切换")
		return
	}
	if e = saveValidation(j, map[string]any{"content_validation_state": "running", "summary": "行数一致，正在校验完整数据内容"}); e != nil {
		block("failed", "无法保存内容校验状态: "+e.Error())
		return
	}
	results, contentMatches, countsChanged := cdc.ValidateCutoverContents(ctx, cfg, counts)
	payload, _ = json.Marshal(results)
	contentState := contentValidationPassed
	if !contentMatches {
		contentState = contentValidationNeedsAcknowledgment
	}
	if e = saveValidation(j, map[string]any{"validation_json": string(payload), "content_validation_state": contentState, "summary": "已记录内容校验结果，正在复核切换边界及自增水位"}); e != nil {
		block("failed", "无法保存内容校验结果: "+e.Error())
		return
	}
	if countsChanged {
		block("mismatch", "数据扫描期间行数发生变化，禁止完成切换")
		return
	}
	// A content scan may exhaust its deadline. The hard checks still have
	// their own deadline and cannot be waived with the content result.
	finalCtx, finalCancel := context.WithTimeout(base, 30*time.Minute)
	defer finalCancel()
	if e = verifyAndSave(finalCtx, j, cfg); e != nil {
		block("failed", e.Error())
		return
	}
	if e = cdc.SyncSequences(finalCtx, cfg); e != nil {
		block("failed", "序列校正失败: "+e.Error())
		return
	}
	fresh, e := store.GetIncrementalJob(j.JobID)
	if e != nil {
		block("failed", "无法读取任务状态: "+e.Error())
		return
	}
	status := "ready_to_cutover"
	summary := "行数及内容校验通过，可以完成切换"
	if !contentMatches {
		status = "ready_with_warnings"
		summary = "内容存在差异或无法完成校验，请查看结果后单独确认是否豁免"
	} else if incrementalCutoverHasWarnings(fresh) {
		status = "ready_with_warnings"
		summary = "校验已通过，请确认同步警告及排除范围"
	}
	var stop chan struct{}
	if j.CutoverScope == tableScope {
		stop = make(chan struct{})
		cutoverWatches.Store(j.CutoverRound, stop)
	}
	updated, err := store.UpdateCutoverRound(j, []string{"validating"}, map[string]any{"status": status, "phase": "ready", "validation_state": "passed", "caught_up": true, "lag_seconds": 0, "last_error": "", "summary": summary})
	if err == nil && updated && j.CutoverScope == tableScope {
		go watchTableCutover(j, cfg, stop)
	} else {
		stopCutoverWatch(j.CutoverRound)
	}
}

func runIncrementalBootstrap(ctx context.Context, j *store.IncrementalMigrationJob, src, dst *store.Connection) (resultErr error) {
	logPhase := "snapshot_init"
	appendIncrementalLifecycleLog(j.JobID, "snapshot_init", "info", "开始建立 MySQL 一致性全量快照")
	defer func() {
		if resultErr == nil || errors.Is(resultErr, cdc.ErrBootstrapReview) {
			return
		}
		level := "error"
		if errors.Is(resultErr, context.Canceled) {
			level = "warn"
		}
		appendIncrementalLifecycleLog(j.JobID, logPhase, level, "全量快照结束: "+resultErr.Error())
	}()
	_ = store.UpdateIncrementalJob(j.JobID, map[string]any{"status": "snapshot", "phase": "snapshot", "summary": "正在建立一致快照"})
	srcCopy := *src
	srcCopy.Database = j.SrcDatabase
	preparationStartedAt := time.Now()
	newReader := source.NewMySQLForPGCDC
	if dst.DBType == "dameng" {
		newReader = source.NewMySQLForDameng
	}
	r, e := newReader(buildDSN(&srcCopy), j.SrcDatabase, source.ConnPoolConfig{MaxOpenConns: 4, MaxIdleConns: 2})
	if e != nil {
		return e
	}
	defer r.Close()
	// Preflight has already expanded wildcards. New names must not enter
	// the destructive bootstrap between preflight and the global snapshot lock.
	cfg := configFromIncremental(j, src, dst)
	var planned []string
	for _, locator := range cfg.LocatorStrategies {
		planned = append(planned, locator.Table)
	}
	var snapshot cdc.SourceSchemaSnapshot
	var inboundForeignKeyDuration time.Duration
	capture := func(tx *sql.Tx) error {
		if err := cdc.CheckSourceIdentity(ctx, tx, j.SourceUUID); err != nil {
			return err
		}
		var tables []cdc.TableInfo
		var err error
		if len(planned) > 0 {
			tables, err = cdc.LoadExactTables(ctx, tx, j.SrcDatabase, planned)
		} else {
			tables, err = cdc.LoadTables(ctx, tx, j.SrcDatabase, j.MigrateMode, j.TableFilter)
		}
		if err != nil {
			return err
		}
		names := make([]string, len(tables))
		for i, table := range tables {
			if !strings.EqualFold(table.Engine, "InnoDB") {
				return fmt.Errorf("全量一致快照要求 InnoDB 表，%s 当前为 %s", table.Name, table.Engine)
			}
			names[i] = table.Name
		}
		if err = r.PinSnapshotTables(ctx, names); err != nil {
			return err
		}
		started := time.Now()
		err = cdc.LoadSourceInboundForeignKeys(ctx, tx, j.SrcDatabase, tables)
		inboundForeignKeyDuration = time.Since(started)
		if err != nil {
			return err
		}
		snapshot, err = cdc.NewSourceSchemaWithDependencies(ctx, tx, j.SrcDatabase, tables)
		return err
	}
	pos, lockDuration, e := r.CaptureSelectedSnapshot(ctx, capture)
	if e != nil {
		return e
	}
	appendIncrementalLifecycleLog(j.JobID, logPhase, "info", fmt.Sprintf("MySQL 全局读锁持有 %s", lockDuration.Round(time.Millisecond)))
	// Persist the timing after the snapshot has released MySQL's read lock.
	appendIncrementalLifecycleLog(j.JobID, logPhase, "info", fmt.Sprintf("读取 MySQL 入向外键完成，耗时 %s", inboundForeignKeyDuration.Round(time.Millisecond)))
	if j.PositionMode != "gtid" {
		pos.GTID = ""
	}
	snapshotPosition := cdc.Position{File: pos.File, Pos: pos.Pos, GTID: pos.GTID}
	appendIncrementalLifecycleLog(j.JobID, "snapshot_init", "info", "已获取一致快照起始位点: "+formatIncrementalPosition(snapshotPosition))
	if e = cdc.ValidateBootstrapNames(ctx, cfg, snapshot); e != nil {
		return e
	}
	saveBootstrap := cdc.SaveTargetBootstrapRecord
	if j.CheckpointManaged {
		saveBootstrap = cdc.InitializeTargetBootstrapRecord
	}
	if e = saveBootstrap(ctx, cfg, cdc.BootstrapRecord{SourceSchema: snapshot, State: "snapshot_in_progress", Position: snapshotPosition, LocatorStrategyVersion: cdc.LocatorStrategyVersion}); e != nil {
		return fmt.Errorf("保存全量快照待完成位点失败: %w", e)
	}
	schemaFields := map[string]any{}
	if e = applySourceSchemaFields(j, snapshot, schemaFields); e != nil {
		return e
	}
	if e = store.UpdateIncrementalJob(j.JobID, schemaFields); e != nil {
		return e
	}
	j.BootstrapState = "snapshot_in_progress"
	j.PendingFile, j.PendingPos, j.PendingGTID = pos.File, pos.Pos, pos.GTID
	if e = store.UpdateIncrementalJob(j.JobID, map[string]any{"bootstrap_state": "snapshot_in_progress", "pending_file": pos.File, "pending_position": pos.Pos, "pending_gtid": pos.GTID}); e != nil {
		return fmt.Errorf("保存全量快照待完成状态失败: %w", e)
	}
	snapshotActive := true
	defer func() {
		if snapshotActive {
			_ = r.FinishSnapshot()
		}
	}()
	allTables, e := r.ListTables(ctx)
	if e != nil {
		return fmt.Errorf("读取全量快照表列表失败: %w", e)
	}
	expectedTables := datamigrate.FilterTables(allTables, j.MigrateMode, j.TableFilter)
	w, e := buildDstWriter(dst, j.TargetSchema, target.ConnPoolConfig{})
	if e != nil {
		return e
	}
	defer w.Close()
	changeOwner, e := cdc.BootstrapChangeOwner(ctx, cfg)
	if e != nil {
		return e
	}
	if !changeOwner && dst.DBType != "dameng" {
		appendIncrementalLifecycleLog(j.JobID, "snapshot", "info", "目标 Schema 无同名角色，表和序列保留创建者所有权")
	}
	lookupObject, closeTracker, e := cdc.NewObjectTracker(cfg)
	if e != nil {
		return e
	}
	defer closeTracker()
	logJob := &datamigrate.Job{LogCh: make(chan string, 4096)}
	journalDone := startIncrementalLogJournal(j.JobID, logJob)
	created := make(map[string]int64)
	onCreated := func(ctx context.Context, name string) {
		id, err := lookupObject(ctx, name)
		if err != nil {
			appendIncrementalLifecycleLog(j.JobID, "snapshot", "warn", fmt.Sprintf("无法确认 %s 对象身份，禁止自动清理: %v", name, err))
			return
		}
		created[name] = id
	}
	m := datamigrate.NewMigrator(r, w, logJob, datamigrate.Config{OnTableCreated: onCreated, MigrationPurpose: "cdc", PreparationStartedAt: preparationStartedAt, PageSize: 20000, MaxParallel: 1, IntraTableParallel: 1, Mode: j.MigrateMode, Filter: j.TableFilter, Content: "both", LowerCaseNames: j.LowerCaseNames, TargetSchema: j.TargetSchema, ChangeOwner: changeOwner, TargetDBType: dst.DBType})
	report := m.Run(ctx)
	close(logJob.LogCh)
	<-journalDone
	if e = ctx.Err(); e != nil {
		return e
	}
	if e = r.FinishSnapshot(); e != nil {
		return e
	}
	snapshotActive = false
	logPhase = "snapshot_validation"
	appendIncrementalLifecycleLog(j.JobID, "snapshot_validation", "info", "一致性全量快照读取事务已结束，正在分类迁移结果")
	// Persist the structured report before strict-mode evaluation. Otherwise a
	// fail_all task would terminate with only transient log lines and the exact
	// failed DDL could no longer be exported.
	preliminaryReview := cdc.BuildBootstrapReview(snapshotPosition, expectedTables, report, j.LowerCaseNames, nil)
	bindCreatedTables(&preliminaryReview, created)
	preliminaryReview.SourceSchema = snapshot
	preliminaryReview.State = "snapshot_in_progress"
	preliminaryReview.LocatorStrategyVersion = cdc.LocatorStrategyVersion
	preliminaryJSON, _ := json.Marshal(preliminaryReview)
	failedCount, failedDDLCount := bootstrapFailureCounts(preliminaryReview.FailedObjects)
	if e = store.UpdateIncrementalJob(j.JobID, map[string]any{
		"bootstrap_report_json": string(preliminaryJSON), "failed_object_count": failedCount, "failed_ddl_count": failedDDLCount,
	}); e != nil {
		return fmt.Errorf("保存全量失败报告摘要失败: %w", e)
	}
	if e = cdc.SaveTargetBootstrapRecord(ctx, cfg, preliminaryReview.BootstrapRecord); e != nil {
		return fmt.Errorf("保存全量失败报告失败: %w", e)
	}
	if j.BootstrapPolicy != "review_and_exclude" {
		if strictErr := strictBootstrapFailure(report, expectedTables); strictErr != nil {
			_ = cdc.AbortTargetBootstrap(context.Background(), cfg)
			preliminaryReview.State = "aborted"
			preliminaryJSON, _ = json.Marshal(preliminaryReview)
			_ = store.UpdateIncrementalJob(j.JobID, map[string]any{"bootstrap_state": "aborted", "bootstrap_report_json": string(preliminaryJSON)})
			return strictErr
		}
	}

	var compatibility map[string]string
	if len(preliminaryReview.EffectiveTables) > 0 {
		viable, err := snapshot.TableInfos(j.SrcDatabase, preliminaryReview.EffectiveTables)
		if err != nil {
			return fmt.Errorf("读取 CDC 表元数据失败: %w", err)
		}
		compatibility, e = cdc.ValidateTargetTableCompatibility(ctx, cfg, viable)
		if e != nil {
			return fmt.Errorf("验证目标表 CDC 兼容性失败: %w", e)
		}
	}
	logPhase = "bootstrap_review"
	review := cdc.BuildBootstrapReview(snapshotPosition, expectedTables, report, j.LowerCaseNames, compatibility)
	bindCreatedTables(&review, created)
	if len(review.EffectiveTables) > 0 {
		viable, err := snapshot.TableInfos(j.SrcDatabase, review.EffectiveTables)
		if err != nil {
			return err
		}
		resolved, err := cdc.ResolveLocatorStrategies(ctx, cfg, viable)
		if err != nil {
			return fmt.Errorf("解析 CDC 行定位策略失败: %w", err)
		}
		review.LocatorStrategies = cdc.LocatorStrategiesFromTables(resolved)
	}
	if len(review.EffectiveTables) > 0 {
		review.SourceSchema, e = snapshot.Select(j.SrcDatabase, review.EffectiveTables)
		if e != nil {
			return e
		}
	}
	review.LocatorStrategyVersion = cdc.LocatorStrategyVersion
	failedCount, failedDDLCount = bootstrapFailureCounts(review.FailedObjects)
	if len(review.ExcludedTables) > 0 {
		if foreignKeys, fkErr := r.GetForeignKeys(ctx); fkErr == nil {
			excluded := make(map[string]bool, len(review.ExcludedTables))
			for _, issue := range review.ExcludedTables {
				excluded[issue.Table] = true
			}
			for _, fk := range foreignKeys {
				if !excluded[fk.TableName] && excluded[fk.RefTable] {
					review.Warnings = append(review.Warnings, fmt.Sprintf("外键 %s.%s 引用了被排除表 %s，引用关系可能阻止清理，请核实依赖", fk.TableName, fk.ConstraintName, fk.RefTable))
				}
			}
		}
	}
	appendIncrementalLifecycleLog(j.JobID, "bootstrap_review", "info", fmt.Sprintf("全量结果分类完成：%d 张表可继续，%d 张表需排除", len(review.EffectiveTables), len(review.ExcludedTables)))
	for _, issue := range review.ExcludedTables {
		appendIncrementalLifecycleLog(j.JobID, "bootstrap_review", "warn", fmt.Sprintf("排除候选表 %s，阶段=%s，错误=%s", issue.Table, issue.Stage, issue.Error))
	}
	for _, warning := range review.Warnings {
		appendIncrementalLifecycleLog(j.JobID, "bootstrap_review", "warn", warning)
	}
	if j.BootstrapPolicy != "review_and_exclude" && len(review.ExcludedTables) > 0 {
		review.State = "aborted"
		payload, _ := json.Marshal(review)
		_ = cdc.SaveTargetBootstrapRecord(context.Background(), cfg, review.BootstrapRecord)
		_ = cdc.AbortTargetBootstrap(context.Background(), cfg)
		_ = store.UpdateIncrementalJob(j.JobID, map[string]any{"bootstrap_state": "aborted", "bootstrap_report_json": string(payload), "failed_object_count": failedCount, "failed_ddl_count": failedDDLCount})
		return fmt.Errorf("全量完成后 CDC 兼容性校验失败: excluded=%d", len(review.ExcludedTables))
	}
	if len(review.EffectiveTables) == 0 {
		review.State = "aborted"
		payload, _ := json.Marshal(review)
		_ = cdc.SaveTargetBootstrapRecord(context.Background(), cfg, review.BootstrapRecord)
		_ = cdc.AbortTargetBootstrap(context.Background(), cfg)
		_ = store.UpdateIncrementalJob(j.JobID, map[string]any{"bootstrap_state": "aborted", "bootstrap_report_json": string(payload), "excluded_table_count": len(review.ExcludedTables), "failed_object_count": failedCount, "failed_ddl_count": failedDDLCount})
		return fmt.Errorf("全量快照没有可安全进入 CDC 的成功表")
	}

	effectiveJSON, _ := json.Marshal(review.EffectiveTables)
	excludedJSON, _ := json.Marshal(review.ExcludedTables)
	reviewJSON, _ := json.Marshal(review)
	if len(review.ExcludedTables) > 0 {
		if e = cdc.SaveTargetBootstrapRecord(ctx, cfg, review.BootstrapRecord); e != nil {
			return fmt.Errorf("保存全量审阅 checkpoint 失败: %w", e)
		}
		j.BootstrapState = "review_pending"
		j.EffectiveJSON, j.ExcludedJSON = string(effectiveJSON), string(excludedJSON)
		j.EffectiveCount, j.ExcludedCount, j.ManifestHash = len(review.EffectiveTables), len(review.ExcludedTables), review.ManifestHash
		locatorJSON, _ := json.Marshal(review.LocatorStrategies)
		primaryCount, uniqueCount, fullRowCount := locatorStrategyCounts(review.LocatorStrategies)
		fields := map[string]any{
			"status": "paused_bootstrap_review", "phase": "bootstrap_review", "bootstrap_state": "review_pending",
			"effective_tables_json": string(effectiveJSON), "excluded_tables_json": string(excludedJSON), "bootstrap_report_json": string(reviewJSON),
			"effective_table_count": len(review.EffectiveTables), "excluded_table_count": len(review.ExcludedTables), "bootstrap_manifest_hash": review.ManifestHash,
			"failed_object_count": failedCount, "failed_ddl_count": failedDDLCount,
			"locator_strategy_version": review.LocatorStrategyVersion, "locator_strategies_json": string(locatorJSON),
			"primary_locator_count": primaryCount, "unique_locator_count": uniqueCount, "full_row_locator_count": fullRowCount,
			"summary": fmt.Sprintf("全量完成：%d 张表可继续，%d 张表待确认排除", len(review.EffectiveTables), len(review.ExcludedTables)),
		}
		if e = applySourceSchemaFields(j, review.SourceSchema, fields); e != nil {
			return e
		}
		if e = store.UpdateIncrementalJob(j.JobID, fields); e != nil {
			return e
		}
		appendIncrementalLifecycleLog(j.JobID, "bootstrap_review", "warn", "全量存在失败表，等待人工确认排除范围后再启动 CDC")
		return cdc.ErrBootstrapReview
	}

	review.State = "completed"
	if e = cdc.FinalizeTargetBootstrap(ctx, cfg, review.BootstrapRecord); e != nil {
		return fmt.Errorf("完成全量 checkpoint 失败: %w", e)
	}
	if e = applyCompletedBootstrapRecord(j, review.BootstrapRecord); e != nil {
		return e
	}
	_ = store.UpdateIncrementalJob(j.JobID, map[string]any{"bootstrap_report_json": string(reviewJSON), "failed_object_count": failedCount, "failed_ddl_count": failedDDLCount})
	appendIncrementalLifecycleLog(j.JobID, "catching_up", "done", "全量快照完成，正在从原始快照位点追赶 binlog")
	return store.UpdateIncrementalJob(j.JobID, map[string]any{"status": "catching_up", "phase": "catching_up", "summary": "全量完成，正在追赶 binlog"})
}

func bootstrapFailureCounts(items []cdc.BootstrapFailedObject) (total, withDDL int) {
	for _, item := range items {
		total++
		if strings.TrimSpace(item.DDL) != "" {
			withDDL++
		}
	}
	return total, withDDL
}

func locatorStrategyCounts(strategies []cdc.LocatorStrategy) (primary, unique, fullRow int) {
	for _, strategy := range strategies {
		switch strategy.Strategy {
		case cdc.LocatorPrimaryKey:
			primary++
		case cdc.LocatorUniqueKey:
			unique++
		case cdc.LocatorFullRow:
			fullRow++
		}
	}
	return
}

func formatIncrementalPosition(position cdc.Position) string {
	filePosition := position.File
	if filePosition != "" {
		filePosition = fmt.Sprintf("%s:%d", position.File, position.Pos)
	}
	if position.GTID == "" {
		return filePosition
	}
	if filePosition == "" {
		return "GTID " + position.GTID
	}
	return filePosition + " · GTID " + position.GTID
}

func strictBootstrapFailure(report datamigrate.MigrationReport, expectedTables []string) error {
	if report.Tables.Total != len(expectedTables) || report.Data.Total != len(expectedTables) || report.Tables.Failed+report.Data.Failed > 0 || report.Tables.Success != report.Tables.Total || report.Data.Success != report.Data.Total {
		return fmt.Errorf("全量快照未完整完成: structure=%d/%d data=%d/%d", report.Tables.Success, report.Tables.Total, report.Data.Success, report.Data.Total)
	}
	for _, row := range report.RowCounts {
		if !row.Match {
			return fmt.Errorf("全量快照行数校验失败: table=%s source=%d target=%d", row.Table, row.Src, row.Dst)
		}
	}
	if len(report.RowCounts) != len(expectedTables) {
		return fmt.Errorf("全量快照行数校验未完整执行: checked=%d expected=%d", len(report.RowCounts), len(expectedTables))
	}
	if report.PrimaryKeys.Failed+report.Indexes.Failed+report.Constraints.Failed+report.Sequences.Failed > 0 {
		return fmt.Errorf("全量快照对象创建失败: primary_keys=%d indexes=%d constraints=%d sequences=%d", report.PrimaryKeys.Failed, report.Indexes.Failed, report.Constraints.Failed, report.Sequences.Failed)
	}
	return nil
}

func configFromIncremental(j *store.IncrementalMigrationJob, src, dst *store.Connection) cdc.Config {
	req := incrementalRequest{SrcDatabase: j.SrcDatabase, TargetSchema: j.TargetSchema, MigrateMode: j.MigrateMode, TableFilter: j.TableFilter, LowerCaseNames: j.LowerCaseNames, ServerID: j.ServerID, StartGTID: j.StartGTID, StartFile: j.StartFile, StartPosition: j.StartPosition}
	cfg := incrementalConfig(req, j.JobID, src, dst)
	cfg.ManagedCheckpoint = j.CheckpointManaged
	cfg.SourceUUID = j.SourceUUID
	_ = json.Unmarshal([]byte(j.SourceSchemaJSON), &cfg.SourceSchema)
	cfg.KeylessChangePolicy = j.KeylessChangePolicy
	cfg.LocatorStrategyVersion = j.LocatorStrategyVersion
	_ = json.Unmarshal([]byte(j.LocatorStrategiesJSON), &cfg.LocatorStrategies)
	if (j.BootstrapDone || (j.StartMode == "incremental_only" && j.ManifestHash != "")) && j.EffectiveJSON != "" {
		var tables []string
		if json.Unmarshal([]byte(j.EffectiveJSON), &tables) == nil && tables != nil {
			cfg.TableNames = tables
		} else {
			// A completed new-format task must never fall back to the original
			// wildcard filter, because that could re-include excluded tables.
			cfg.TableNames = []string{}
		}
	}
	if j.StartMode == "incremental_only" && j.ManifestHash != "" {
		_ = json.Unmarshal([]byte(j.ExcludedJSON), &cfg.ScopeExclusions)
		cfg.ScopeManifestHash = j.ManifestHash
	}
	return cfg
}

func applyCompletedBootstrapRecord(j *store.IncrementalMigrationJob, record cdc.BootstrapRecord) error {
	if record.LocatorStrategyVersion != cdc.LocatorStrategyVersion {
		return fmt.Errorf("CDC 定位策略版本不兼容，旧任务不能恢复，请重新执行全量快照")
	}
	effectiveJSON, _ := json.Marshal(record.EffectiveTables)
	excludedJSON, _ := json.Marshal(record.ExcludedTables)
	legacyScope := record.ManifestHash == "" && len(record.EffectiveTables) == 0 && len(record.ExcludedTables) == 0
	j.BootstrapDone = true
	j.BootstrapState = "completed"
	j.StartFile, j.StartPosition, j.StartGTID = record.Position.File, record.Position.Pos, record.Position.GTID
	j.CheckpointFile, j.CheckpointPos, j.CheckpointGTID = record.Position.File, record.Position.Pos, record.Position.GTID
	fields := map[string]any{
		"bootstrap_completed": true, "bootstrap_state": "completed",
		"start_file": record.Position.File, "start_position": record.Position.Pos, "start_gtid": record.Position.GTID,
		"checkpoint_file": record.Position.File, "checkpoint_position": record.Position.Pos, "checkpoint_gtid": record.Position.GTID,
	}
	locatorJSON, _ := json.Marshal(record.LocatorStrategies)
	primaryCount, uniqueCount, fullRowCount := locatorStrategyCounts(record.LocatorStrategies)
	j.LocatorStrategyVersion, j.LocatorStrategiesJSON = record.LocatorStrategyVersion, string(locatorJSON)
	j.PrimaryLocatorCount, j.UniqueLocatorCount, j.FullRowLocatorCount = primaryCount, uniqueCount, fullRowCount
	fields["locator_strategy_version"], fields["locator_strategies_json"] = record.LocatorStrategyVersion, string(locatorJSON)
	fields["primary_locator_count"], fields["unique_locator_count"], fields["full_row_locator_count"] = primaryCount, uniqueCount, fullRowCount
	failedCount, failedDDLCount := bootstrapFailureCounts(record.FailedObjects)
	j.FailedObjectCount, j.FailedDDLCount = failedCount, failedDDLCount
	fields["failed_object_count"], fields["failed_ddl_count"] = failedCount, failedDDLCount
	if !legacyScope {
		j.EffectiveJSON, j.ExcludedJSON = string(effectiveJSON), string(excludedJSON)
		j.EffectiveCount, j.ExcludedCount, j.ManifestHash = len(record.EffectiveTables), len(record.ExcludedTables), record.ManifestHash
		fields["effective_tables_json"], fields["excluded_tables_json"] = string(effectiveJSON), string(excludedJSON)
		fields["effective_table_count"], fields["excluded_table_count"] = len(record.EffectiveTables), len(record.ExcludedTables)
		fields["bootstrap_manifest_hash"] = record.ManifestHash
	}
	if err := applySourceSchemaFields(j, record.SourceSchema, fields); err != nil {
		return err
	}
	return store.UpdateIncrementalJob(j.JobID, fields)
}

func applySourceSchemaFields(j *store.IncrementalMigrationJob, snapshot cdc.SourceSchemaSnapshot, fields map[string]any) error {
	if snapshot.Version == 0 && !j.CheckpointManaged && j.DstDBType != "dameng" {
		return nil
	}
	if err := snapshot.Validate(j.SrcDatabase); err != nil {
		return err
	}
	b, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	j.SourceSchemaVersion, j.SourceSchemaJSON = snapshot.Version, string(b)
	fields["source_schema_version"], fields["source_schema_json"] = snapshot.Version, string(b)
	return nil
}

func applyReviewBootstrapRecord(j *store.IncrementalMigrationJob, record cdc.BootstrapRecord) error {
	if record.LocatorStrategyVersion != cdc.LocatorStrategyVersion {
		return fmt.Errorf("CDC 定位策略版本不兼容，旧任务不能恢复，请重新执行全量快照")
	}
	effectiveJSON, _ := json.Marshal(record.EffectiveTables)
	excludedJSON, _ := json.Marshal(record.ExcludedTables)
	j.BootstrapState = "review_pending"
	j.PendingFile, j.PendingPos, j.PendingGTID = record.Position.File, record.Position.Pos, record.Position.GTID
	j.EffectiveJSON, j.ExcludedJSON = string(effectiveJSON), string(excludedJSON)
	j.EffectiveCount, j.ExcludedCount, j.ManifestHash = len(record.EffectiveTables), len(record.ExcludedTables), record.ManifestHash
	failedCount, failedDDLCount := bootstrapFailureCounts(record.FailedObjects)
	locatorJSON, _ := json.Marshal(record.LocatorStrategies)
	primaryCount, uniqueCount, fullRowCount := locatorStrategyCounts(record.LocatorStrategies)
	j.FailedObjectCount, j.FailedDDLCount = failedCount, failedDDLCount
	fields := map[string]any{
		"status": "paused_bootstrap_review", "phase": "bootstrap_review", "bootstrap_state": "review_pending",
		"pending_file": record.Position.File, "pending_position": record.Position.Pos, "pending_gtid": record.Position.GTID,
		"effective_tables_json": string(effectiveJSON), "excluded_tables_json": string(excludedJSON),
		"effective_table_count": len(record.EffectiveTables), "excluded_table_count": len(record.ExcludedTables),
		"bootstrap_manifest_hash": record.ManifestHash, "summary": "全量存在失败表，请确认排除范围后继续",
		"failed_object_count": failedCount, "failed_ddl_count": failedDDLCount,
		"locator_strategy_version": record.LocatorStrategyVersion, "locator_strategies_json": string(locatorJSON),
		"primary_locator_count": primaryCount, "unique_locator_count": uniqueCount, "full_row_locator_count": fullRowCount,
	}
	if err := applySourceSchemaFields(j, record.SourceSchema, fields); err != nil {
		return err
	}
	return store.UpdateIncrementalJob(j.JobID, fields)
}

func runCDC(ctx context.Context, j *store.IncrementalMigrationJob, src, dst *store.Connection) error {
	return runCDCFromStart(ctx, j, src, dst, false)
}

func runCDCFromStart(ctx context.Context, j *store.IncrementalMigrationJob, src, dst *store.Connection, fresh bool) error {
	cfg := configFromIncremental(j, src, dst)
	cfg.RequireExistingCheckpoint = j.CheckpointManaged && !fresh
	baseI, baseU, baseD, baseS, baseW := j.InsertCount, j.UpdateCount, j.DeleteCount, j.SkippedCount, j.WarningCount
	var mu sync.Mutex
	var criticalPersistenceErr error
	var lastStatus string
	h := cdc.Hooks{Status: func(status, phase, summary string) {
		if lastStatus == "reconnecting" && (status == "running" || status == "catching_up") {
			appendIncrementalLifecycleLog(j.JobID, phase, "info", "已按目标检查点恢复同步")
		}
		lastStatus = status
		if status == "reconnecting" {
			appendIncrementalLifecycleLog(j.JobID, phase, "warn", summary)
		}

		if status == "cutting_over" {
			return
		} // prepare owns the persisted round
		_, _ = store.UpdateIncrementalJobIfStatus(j.JobID, []string{"initializing", "snapshot", "catching_up", "running", "reconnecting", "paused_bootstrap_review"}, map[string]any{"status": status, "phase": phase, "summary": summary})
	},
		Stats: func(s cdc.Stats) {
			mu.Lock()
			defer mu.Unlock()
			fields := map[string]any{"insert_count": baseI + s.Inserts, "update_count": baseU + s.Updates, "delete_count": baseD + s.Deletes, "skipped_count": baseS + s.Skipped, "warning_count": baseW + s.Warnings, "checkpoint_file": s.Position.File, "checkpoint_position": s.Position.Pos, "checkpoint_gtid": s.Position.GTID, "source_head_file": s.SourceHead.File, "source_head_position": s.SourceHead.Pos, "source_head_gtid": s.SourceHead.GTID, "caught_up": s.CaughtUp, "lag_seconds": s.LagSeconds}
			fields["buffered_bytes"] = s.BufferedBytes
			fields["peak_buffered_bytes"] = max(j.PeakBufferedBytes, s.PeakBufferedBytes)
			fields["reconnect_count"] = j.ReconnectCount + s.ReconnectCount
			if !s.LastProbeAt.IsZero() {
				fields["last_probe_at"] = s.LastProbeAt
			}
			if !s.LastCommitAt.IsZero() {
				fields["last_commit_at"] = s.LastCommitAt
			}
			if !s.LastEventAt.IsZero() {
				fields["last_event_at"] = s.LastEventAt
			}
			_ = store.UpdateIncrementalJob(j.JobID, fields)
		},
		DDL: func(sqlText string, p cdc.Position) {
			criticalPersistenceErr = store.UpdateIncrementalJob(j.JobID, map[string]any{"status": "paused_ddl", "phase": "paused", "summary": "检测到源库 DDL，需人工处理", "blocking_ddl": sqlText, "blocking_file": p.File, "blocking_position": p.Pos, "blocking_gtid": p.GTID})
		},
		RowConflict: func(conflict cdc.RowConflict) {
			criticalPersistenceErr = store.UpdateIncrementalJob(j.JobID, map[string]any{
				"status": "paused_row_conflict", "phase": "paused", "summary": "目标端更新前记录无法唯一定位，请修复后恢复",
				"conflict_table": conflict.Table, "conflict_action": conflict.Action, "conflict_file": conflict.Position.File,
				"conflict_position": conflict.Position.Pos, "conflict_gtid": conflict.Position.GTID,
				"conflict_error": conflict.Error, "conflict_before_hash": conflict.BeforeHash,
			})
		}}
	err := cdc.NewRunner(cfg, h).Run(ctx)
	if criticalPersistenceErr != nil {
		return fmt.Errorf("保存增量阻塞状态失败，目标检查点保留: %w", criticalPersistenceErr)
	}
	return err
}

func ownedIncremental(c *gin.Context) (*store.IncrementalMigrationJob, bool) {
	j, e := store.GetIncrementalJob(c.Param("jobID"))
	if e != nil || (!middleware.IsAdmin(c) && j.OwnerID != middleware.GetCurrentUserID(c)) {
		c.JSON(404, gin.H{"error": "增量任务不存在"})
		return nil, false
	}
	return j, true
}
func ListIncremental(c *gin.Context) {
	filter, e := parseJobListFilter(c, incrementalListStatuses, false)
	if e != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": e.Error()})
		return
	}
	j, e := store.QueryIncrementalJobsWithConn(middleware.GetCurrentUserID(c), middleware.IsAdmin(c), filter)
	if e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	for i := range j.Items {
		expireIncrementalProbe(&j.Items[i].IncrementalMigrationJob, time.Now())
	}
	c.JSON(200, j)
}
func GetIncremental(c *gin.Context) {
	j, ok := ownedIncremental(c)
	if !ok {
		return
	}
	detail, e := store.GetIncrementalJobWithConn(j.JobID)
	if e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	expireIncrementalProbe(&detail.IncrementalMigrationJob, time.Now())
	c.JSON(200, detail)
}

func GetIncrementalBootstrapReview(c *gin.Context) {
	j, ok := ownedIncremental(c)
	if !ok {
		return
	}
	var storedReview cdc.BootstrapReview
	hasStoredReview := j.BootstrapReport != "" && json.Unmarshal([]byte(j.BootstrapReport), &storedReview) == nil
	dst, e := store.GetConnection(j.DstConnID)
	if e != nil {
		if hasStoredReview {
			c.JSON(200, storedReview)
			return
		}
		c.JSON(400, gin.H{"error": "目标连接已删除"})
		return
	}
	reviewCfg := cdc.Config{JobID: j.JobID, TargetDSN: buildDSN(dst), TargetDBType: dst.DBType, TargetSchema: j.TargetSchema, LowerCaseNames: j.LowerCaseNames,
		ManagedCheckpoint: j.CheckpointManaged, RequireExistingCheckpoint: hasStoredReview}
	record, exists, e := cdc.LoadTargetBootstrapRecord(c.Request.Context(), reviewCfg)
	if hasStoredReview && (e != nil || !exists) {
		c.JSON(200, storedReview)
		return
	}
	if e != nil {
		c.JSON(500, gin.H{"error": "读取目标 bootstrap checkpoint 失败: " + e.Error()})
		return
	}
	if !exists && j.StartMode == "incremental_only" && j.ManifestHash != "" {
		record = cdc.BootstrapRecord{State: "completed", Position: cdc.Position{File: j.StartFile, Pos: j.StartPosition, GTID: j.StartGTID},
			ManifestHash: j.ManifestHash, LocatorStrategyVersion: j.LocatorStrategyVersion}
		_ = json.Unmarshal([]byte(j.EffectiveJSON), &record.EffectiveTables)
		_ = json.Unmarshal([]byte(j.ExcludedJSON), &record.ExcludedTables)
		_ = json.Unmarshal([]byte(j.LocatorStrategiesJSON), &record.LocatorStrategies)
		exists = len(record.EffectiveTables) > 0
	}
	if !exists {
		c.JSON(404, gin.H{"error": "该任务没有可用的 bootstrap 审阅记录"})
		return
	}
	review := cdc.BootstrapReview{BootstrapRecord: record, RequestedCount: len(record.EffectiveTables) + len(record.ExcludedTables)}
	if hasStoredReview {
		review = storedReview
		review.BootstrapRecord = record
	}
	// The live checkpoint position advances after CDC starts, while the review
	// must continue to show the original consistent-snapshot position.
	if j.PendingFile != "" || j.PendingGTID != "" {
		review.Position = cdc.Position{File: j.PendingFile, Pos: j.PendingPos, GTID: j.PendingGTID}
	}
	if review.RequestedCount == 0 {
		review.RequestedCount = len(record.EffectiveTables) + len(record.ExcludedTables)
	}
	c.JSON(200, review)
}

type acceptBootstrapExclusionsRequest struct {
	ManifestHash string `json:"manifest_hash" binding:"required"`
	Acknowledge  bool   `json:"acknowledge" binding:"required"`
}

func AcceptIncrementalBootstrapExclusions(c *gin.Context) {
	defer lockControl(c.Param("jobID"))()
	var req acceptBootstrapExclusionsRequest
	if e := c.ShouldBindJSON(&req); e != nil || !req.Acknowledge {
		c.JSON(400, gin.H{"error": "必须明确确认排除表清单"})
		return
	}
	incrementalStartMu.Lock()
	defer incrementalStartMu.Unlock()
	j, ok := ownedIncremental(c)
	if !ok {
		return
	}
	if message := incrementalSchemaError(j); message != "" {
		c.JSON(409, gin.H{"error": message})
		return
	}
	if j.Status != "paused_bootstrap_review" && j.BootstrapState != "completed" {
		c.JSON(409, gin.H{"error": "任务当前不处于全量排除审阅状态"})
		return
	}
	src, e := store.GetConnection(j.SrcConnID)
	if e != nil {
		c.JSON(400, gin.H{"error": "源连接已删除"})
		return
	}
	dst, e := store.GetConnection(j.DstConnID)
	if e != nil {
		c.JSON(400, gin.H{"error": "目标连接已删除"})
		return
	}
	if e = checkIncrementalRecovery(c.Request.Context(), j, src, dst); e != nil {
		c.JSON(409, gin.H{"error": e.Error()})
		return
	}
	cfg := configFromIncremental(j, src, dst)
	record, exists, e := cdc.LoadTargetBootstrapRecord(c.Request.Context(), cfg)
	if e != nil {
		c.JSON(500, gin.H{"error": "读取目标 bootstrap checkpoint 失败: " + e.Error()})
		return
	}
	if !exists || (record.State != "review_pending" && record.State != "completed") {
		c.JSON(409, gin.H{"error": "目标 bootstrap checkpoint 不可确认"})
		return
	}
	if req.ManifestHash != record.ManifestHash || req.ManifestHash != j.ManifestHash {
		c.JSON(409, gin.H{"error": "排除表清单已变化，请刷新后重新确认"})
		return
	}
	if record.State == "completed" && j.BootstrapDone && j.Status != "paused_bootstrap_review" {
		c.JSON(200, gin.H{"message": "失败表排除已确认，任务已进入后续阶段"})
		return
	}
	if record.State == "review_pending" {
		if e = cdc.ValidatePositionAvailable(c.Request.Context(), cfg, record.Position); e != nil {
			c.JSON(409, gin.H{"error": "原始快照位点已不可继续: " + e.Error()})
			return
		}
		if e = cdc.FinalizeTargetBootstrap(c.Request.Context(), cfg, record); e != nil {
			c.JSON(500, gin.H{"error": "确认排除表失败: " + e.Error()})
			return
		}
		record.State = "completed"
	} else if e = cdc.ValidatePositionAvailable(c.Request.Context(), cfg, record.Position); e != nil {
		// Covers the crash window after the target committed the manifest but
		// before SQLite moved the task out of bootstrap review.
		c.JSON(409, gin.H{"error": "原始快照位点已不可继续: " + e.Error()})
		return
	}
	if e = applyCompletedBootstrapRecord(j, record); e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	if e = store.UpdateIncrementalJob(j.JobID, map[string]any{"status": "catching_up", "phase": "catching_up", "last_error": "", "summary": "已确认排除失败表，正在从原始快照位点追赶 binlog"}); e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	appendIncrementalLifecycleLog(j.JobID, "catching_up", "done", fmt.Sprintf("用户已确认排除 %d 张失败表，成功表开始追赶 binlog", len(record.ExcludedTables)))
	j.Status, j.Phase = "catching_up", "catching_up"
	if !cdc.Registry.Running(j.JobID) {
		launchIncremental(j, src, dst)
	}
	c.JSON(200, gin.H{"message": "已确认排除失败表，成功表开始追赶 binlog"})
}
func PauseIncremental(c *gin.Context) {
	defer lockControl(c.Param("jobID"))()
	j, ok := ownedIncremental(c)
	if !ok {
		return
	}
	if j.StartMode == "full_then_cdc" && !j.BootstrapDone {
		c.JSON(409, gin.H{"error": "全量快照阶段不支持可恢复暂停；若必须中断，请放弃任务后显式新建"})
		return
	}
	if j.Phase == "checking_history" {
		c.JSON(409, gin.H{"error": "历史核验尚未建立检查点，如需取消请放弃任务"})
		return
	}
	changed, err := store.UpdateIncrementalJobIfStatus(j.JobID, []string{"initializing", "running", "catching_up", "reconnecting"}, map[string]any{"status": "pausing", "phase": "pausing", "caught_up": false})
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if !changed {
		c.JSON(409, gin.H{"error": "任务状态已变化，请刷新后重试"})
		return
	}
	if !cdc.Registry.Cancel(j.JobID, "pause") {
		_, _ = store.UpdateIncrementalJobIfStatus(j.JobID, []string{"pausing"}, map[string]any{"status": j.Status, "phase": j.Phase})
		c.JSON(409, gin.H{"error": "任务当前未运行"})
		return
	}

	c.JSON(200, gin.H{"message": "正在安全暂停"})
}

type completeCutoverRequest struct {
	Round                        string `json:"cutover_round"`
	AcknowledgeWarnings          bool   `json:"acknowledge_warnings"`
	AcknowledgeExclusions        bool   `json:"acknowledge_exclusions"`
	AcknowledgeContentValidation bool   `json:"acknowledge_content_validation"`
	WaiverReason                 string `json:"content_validation_waiver_reason"`
}

const (
	contentValidationPassed              = "passed"
	contentValidationNeedsAcknowledgment = "needs_acknowledgment"
	contentValidationWaived              = "waived"
)

func incrementalCutoverHasWarnings(j *store.IncrementalMigrationJob) bool {
	return j.SkippedCount > 0 || j.WarningCount > 0 || j.ExcludedCount > 0
}

func StopIncremental(c *gin.Context) {
	defer lockControl(c.Param("jobID"))()
	j, ok := ownedIncremental(c)
	if !ok {
		return
	}
	if j.Status != "ready_to_cutover" && j.Status != "ready_with_warnings" {
		c.JSON(409, gin.H{"error": "必须先停止源库写入并执行“准备切换”，待追平和校验通过后才能完成切换"})
		return
	}
	waiveContent := j.ContentValidationState == contentValidationNeedsAcknowledgment
	if j.ValidationState != "passed" || (j.ContentValidationState != contentValidationPassed && !waiveContent) {
		c.JSON(409, gin.H{"error": "本次切换缺少完整的校验结果，请取消切换后重新准备切换"})
		return
	}
	var req completeCutoverRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(400, gin.H{"error": "切换确认请求格式无效"})
		return
	}
	if req.Round != j.CutoverRound {
		c.JSON(409, gin.H{"error": "切换轮次已失效，请刷新后重新确认"})
		return
	}
	if waiveContent && !req.AcknowledgeContentValidation {
		c.JSON(409, gin.H{"error": "内容校验存在差异或无法完成，必须单独确认豁免后才能完成切换"})
		return
	}
	if waiveContent {
		req.WaiverReason = strings.TrimSpace(req.WaiverReason)
		if (req.Round != "" && req.WaiverReason == "") || utf8.RuneCountInString(req.WaiverReason) > 500 {
			c.JSON(409, gin.H{"error": "请填写内容校验豁免原因，最多 500 字"})
			return
		}
		if req.WaiverReason == "" {
			req.WaiverReason = "旧版请求未提供豁免原因"
		}
	}
	if incrementalCutoverHasWarnings(j) && !req.AcknowledgeWarnings {
		c.JSON(409, gin.H{"error": "存在同步警告，必须明确确认风险后才能完成切换"})
		return
	}
	if j.ExcludedCount > 0 && !req.AcknowledgeExclusions {
		c.JSON(409, gin.H{"error": "本次迁移排除了部分表，必须再次确认迁移范围后才能完成切换"})
		return
	}
	src, e := store.GetConnection(j.SrcConnID)
	if e != nil {
		c.JSON(400, gin.H{"error": "源连接已删除"})
		return
	}
	dst, e := store.GetConnection(j.DstConnID)
	if e != nil {
		c.JSON(400, gin.H{"error": "目标连接已删除"})
		return
	}
	ctx := c.Request.Context()
	cfg, err := cutoverConfig(ctx, j, src, dst, true)
	if err != nil {
		blockTableCutover(j, err)
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	// Recheck the source first, so a late write produces a precise error.
	if _, err = verifyCutover(ctx, j, cfg, cutoverBoundary(j)); err != nil {
		blockTableCutover(j, err)
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	if _, match, err := cdc.ValidateCounts(ctx, cfg); err != nil || !match {
		if err == nil {
			err = fmt.Errorf("源库和目标库行数不一致，禁止完成切换")
		}
		blockTableCutover(j, err)
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	if err = cdc.SyncSequences(ctx, cfg); err != nil {
		blockTableCutover(j, err)
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	head, err := verifyCutover(ctx, j, cfg, cutoverBoundary(j))
	if err != nil {
		blockTableCutover(j, err)
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	now := time.Now()
	fields := map[string]any{"status": "stopped", "phase": "completed", "last_error": "", "summary": "切换边界复核通过，CDC 已完成", "finished_at": &now}
	for key, value := range verifiedFields(head) {
		fields[key] = value
	}
	if waiveContent {
		fields["content_validation_state"] = contentValidationWaived
		fields["content_validation_waived_by"] = middleware.GetCurrentUserID(c)
		fields["content_validation_waived_at"] = &now
		fields["content_validation_waiver_reason"] = req.WaiverReason
		fields["summary"] = "内容校验已人工豁免，切换完成"
	}
	updated, e := store.CompleteIncrementalCutover(j, fields)
	if e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	if !updated {
		c.JSON(409, gin.H{"error": "任务状态已变化，请刷新后重试"})
		return
	}
	stopCutoverWatch(j.CutoverRound)
	releaseIncrementalTarget(c.Request.Context(), j, src, dst)
	if waiveContent {
		c.JSON(200, gin.H{"message": "内容校验已人工豁免，切换完成"})
		return
	}
	c.JSON(200, gin.H{"message": "增量迁移已安全完成"})
}

func CancelIncrementalCutover(c *gin.Context) {
	defer lockControl(c.Param("jobID"))()
	j, ok := ownedIncremental(c)
	if !ok {
		return
	}
	if !slices.Contains([]string{"cutting_over", "validating", "ready_to_cutover", "ready_with_warnings", "cutover_blocked"}, j.Status) {
		c.JSON(409, gin.H{"error": "任务当前不在切换流程"})
		return
	}
	req, err := decodeCutover(c)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if req.Round != j.CutoverRound {
		c.JSON(409, gin.H{"error": "切换轮次已失效，请刷新后重试"})
		return
	}
	running := cdc.Registry.Running(j.JobID)
	var src, dst *store.Connection
	if !running {
		var e error
		src, e = store.GetConnection(j.SrcConnID)
		if e != nil {
			c.JSON(400, gin.H{"error": "源连接已删除"})
			return
		}
		dst, e = store.GetConnection(j.DstConnID)
		if e != nil {
			c.JSON(400, gin.H{"error": "目标连接已删除"})
			return
		}
		if e = checkIncrementalRecovery(c.Request.Context(), j, src, dst); e != nil {
			c.JSON(409, gin.H{"error": e.Error()})
			return
		}
	}
	// The applier is restarted only after all readers from this round exit.
	if value, exists := validationWorkers.Load(j.JobID); exists {
		worker := value.(*validationWorker)
		worker.cancel()
		select {
		case <-worker.done:
		case <-c.Request.Context().Done():
			return
		}
	}
	// Wait for the applier to report a fresh position before another prepare.
	// It may be opening the checkpoint or draining the previous boundary.
	fields := clearCutover("initializing", "initializing", "已取消切换，正在恢复持续同步")
	updated, e := store.UpdateCutoverRound(j, []string{"cutting_over", "validating", "ready_to_cutover", "ready_with_warnings", "cutover_blocked"}, fields)
	if e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	if !updated {
		c.JSON(409, gin.H{"error": "切换状态已变化，请刷新后重试"})
		return
	}
	stopCutoverWatch(j.CutoverRound)
	if running {
		cdc.Registry.ClearCutover(j.JobID)
	} else {
		j.Status, j.Phase = "initializing", "initializing"
		j.CutoverFile, j.CutoverPos, j.CutoverGTID, j.CutoverRound = "", 0, "", ""
		launchIncremental(j, src, dst)
	}
	c.JSON(200, gin.H{"message": "已取消切换，正在恢复同步"})
}

func AbortIncremental(c *gin.Context) {
	defer lockControl(c.Param("jobID"))()
	incrementalStartMu.Lock()
	defer incrementalStartMu.Unlock()
	j, ok := ownedIncremental(c)
	if !ok {
		return
	}
	if j.Status == "stopped" || j.Status == "aborted" {
		c.JSON(409, gin.H{"error": "任务已终止"})
		return
	}
	if j.Status == "validating" {
		c.JSON(409, gin.H{"error": "正在执行最终校验，请等待校验完成后再操作"})
		return
	}
	if cdc.Registry.Running(j.JobID) {
		if !cdc.Registry.Cancel(j.JobID, "abort") {
			c.JSON(409, gin.H{"error": "任务已在执行其他生命周期操作"})
			return
		}
	} else {
		if j.StartMode == "full_then_cdc" && !j.BootstrapDone {
			if src, srcErr := store.GetConnection(j.SrcConnID); srcErr == nil {
				if dst, dstErr := store.GetConnection(j.DstConnID); dstErr == nil {
					_ = cdc.AbortTargetBootstrap(c.Request.Context(), configFromIncremental(j, src, dst))
				}
			}
		}
		now := time.Now()
		updated, e := store.UpdateIncrementalJobIfStatus(j.JobID, []string{j.Status}, map[string]any{"status": "aborted", "phase": "aborted", "bootstrap_state": "aborted", "summary": "任务已放弃", "finished_at": &now})
		if e != nil {
			c.JSON(500, gin.H{"error": e.Error()})
			return
		}
		if !updated {
			c.JSON(409, gin.H{"error": "任务状态已变化，请刷新后重试"})
			return
		}
		stopCutoverWatch(j.CutoverRound)
		if j.CheckpointManaged {
			src, srcErr := store.GetConnection(j.SrcConnID)
			dst, dstErr := store.GetConnection(j.DstConnID)
			if srcErr == nil && dstErr == nil {
				releaseIncrementalTarget(c.Request.Context(), j, src, dst)
			}
		}
		if j.StartMode == "full_then_cdc" && !j.BootstrapDone {
			appendIncrementalLifecycleLog(j.JobID, "snapshot_init", "warn", "用户已放弃未完成的全量任务")
		}
	}
	c.JSON(200, gin.H{"message": "任务已放弃"})
}

func ResumeIncremental(c *gin.Context) {
	defer lockControl(c.Param("jobID"))()
	incrementalStartMu.Lock()
	defer incrementalStartMu.Unlock()
	j, ok := ownedIncremental(c)
	if !ok {
		return
	}
	if message := incrementalSchemaError(j); message != "" {
		c.JSON(409, gin.H{"error": message})
		return
	}
	if cdc.Registry.Running(j.JobID) {
		c.JSON(409, gin.H{"error": "任务已在运行"})
		return
	}
	if j.LocatorStrategyVersion != cdc.LocatorStrategyVersion {
		c.JSON(409, gin.H{"error": "CDC定位策略已升级，旧任务不能恢复，请重新执行全量快照"})
		return
	}
	if !slices.Contains([]string{"paused_manual", "paused_restart", "failed", "paused_row_conflict"}, j.Status) {
		c.JSON(409, gin.H{"error": "任务当前状态不能恢复"})
		return
	}
	src, e := store.GetConnection(j.SrcConnID)
	if e != nil {
		c.JSON(400, gin.H{"error": "源连接已删除"})
		return
	}
	dst, e := store.GetConnection(j.DstConnID)
	if e != nil {
		c.JSON(400, gin.H{"error": "目标连接已删除"})
		return
	}
	if j.BootstrapState == "history_failed" {
		c.JSON(409, gin.H{"error": "历史核验失败，未建立检查点，请核对起点并新建任务"})
		return
	}
	if e = checkIncrementalRecovery(c.Request.Context(), j, src, dst); e != nil {
		c.JSON(409, gin.H{"error": e.Error()})
		return
	}
	if j.StartMode == "full_then_cdc" && !j.BootstrapDone {
		cfg := configFromIncremental(j, src, dst)
		record, exists, loadErr := cdc.LoadTargetBootstrapRecord(c.Request.Context(), cfg)
		if loadErr != nil {
			c.JSON(500, gin.H{"error": "读取目标 checkpoint 失败，已禁止自动重跑全量: " + loadErr.Error()})
			return
		}
		if !exists {
			c.JSON(409, gin.H{"error": "全量快照未完成，不能安全断点恢复，也不会自动删表重跑；请放弃此任务后显式新建"})
			return
		}
		if record.State == "review_pending" {
			_ = applyReviewBootstrapRecord(j, record)
			c.JSON(409, gin.H{"error": "全量存在失败表，请使用“接受排除并继续”，不能通过普通恢复绕过人工确认"})
			return
		}
		if record.State != "completed" {
			c.JSON(409, gin.H{"error": "全量快照状态为 " + record.State + "，不能安全恢复，也不会自动删表重跑"})
			return
		}
		if e = applyCompletedBootstrapRecord(j, record); e != nil {
			c.JSON(500, gin.H{"error": e.Error()})
			return
		}
	}
	fields := clearCutover("initializing", "initializing", "正在从目标 checkpoint 恢复")
	maps.Copy(fields, map[string]any{
		"conflict_table": "", "conflict_action": "", "conflict_file": "", "conflict_position": 0,
		"conflict_gtid": "", "conflict_error": "", "conflict_before_hash": "",
	})
	updated, e := store.UpdateIncrementalJobIfStatus(j.JobID, []string{"paused_manual", "paused_restart", "failed", "paused_row_conflict"}, fields)
	if e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	if !updated {
		c.JSON(409, gin.H{"error": "任务状态已变化，请刷新后重试"})
		return
	}
	j.Status = "initializing"
	launchIncremental(j, src, dst)
	c.JSON(200, gin.H{"message": "任务已恢复"})
}

func AckIncrementalDDL(c *gin.Context) {
	defer lockControl(c.Param("jobID"))()
	incrementalStartMu.Lock()
	defer incrementalStartMu.Unlock()
	j, ok := ownedIncremental(c)
	if !ok {
		return
	}
	if message := incrementalSchemaError(j); message != "" {
		c.JSON(409, gin.H{"error": message})
		return
	}
	if cdc.Registry.Running(j.JobID) {
		c.JSON(409, gin.H{"error": "任务尚未退出，请稍后确认 DDL"})
		return
	}
	if j.Status != "paused_ddl" {
		c.JSON(409, gin.H{"error": "任务没有待确认 DDL"})
		return
	}
	var ack struct {
		Boundary *cdc.Position `json:"boundary"`
		Reviewed bool          `json:"data_reviewed"`
	}
	if c.Request.Body != nil {
		if err := c.ShouldBindJSON(&ack); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(400, gin.H{"error": "DDL 确认请求格式无效"})
			return
		}
	}
	if ack.Boundary != nil && *ack.Boundary != (cdc.Position{File: j.BlockingFile, Pos: j.BlockingPos, GTID: j.BlockingGTID}) {
		c.JSON(409, gin.H{"error": "待确认的 DDL 已变化，请重新核对"})
		return
	}
	if cdc.DDLRequiresDataReview(j.BlockingDDL) && (!ack.Reviewed || ack.Boundary == nil) {
		c.JSON(409, gin.H{"error": "此 DDL 可能改变数据，请先在目标处理并核对受影响数据，再确认当前 DDL 位点"})
		return
	}
	src, e := store.GetConnection(j.SrcConnID)
	if e != nil {
		c.JSON(400, gin.H{"error": "源连接已删除"})
		return
	}
	dst, e := store.GetConnection(j.DstConnID)
	if e != nil {
		c.JSON(400, gin.H{"error": "目标连接已删除"})
		return
	}
	if e = checkIncrementalRecovery(c.Request.Context(), j, src, dst); e != nil {
		c.JSON(409, gin.H{"error": e.Error()})
		return
	}
	cfg := configFromIncremental(j, src, dst)
	p := cdc.Position{File: j.BlockingFile, Pos: j.BlockingPos, GTID: j.BlockingGTID}
	fields := clearCutover("initializing", "initializing", "DDL 已确认，正在从目标 checkpoint 恢复")
	fields["blocking_ddl"], fields["blocking_file"], fields["blocking_position"], fields["blocking_gtid"] = "", "", 0, ""
	record, err := cdc.AcknowledgeDDLRecord(c.Request.Context(), cfg, p)
	if err != nil {
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	if err = applySourceSchemaFields(j, record.SourceSchema, fields); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	locators, err := json.Marshal(record.LocatorStrategies)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	j.LocatorStrategiesJSON = string(locators)
	fields["locator_strategies_json"] = string(locators)
	primary, unique, full := locatorStrategyCounts(record.LocatorStrategies)
	fields["primary_locator_count"], fields["unique_locator_count"], fields["full_row_locator_count"] = primary, unique, full
	p = record.Position
	fields["checkpoint_file"], fields["checkpoint_position"], fields["checkpoint_gtid"] = p.File, p.Pos, p.GTID
	updated, e := store.UpdateIncrementalJobIfStatus(j.JobID, []string{"paused_ddl"}, fields)
	if e != nil {
		c.JSON(500, gin.H{"error": e.Error()})
		return
	}
	if !updated {
		c.JSON(409, gin.H{"error": "任务状态已变化，请刷新后重试"})
		return
	}
	j.CheckpointFile, j.CheckpointPos, j.CheckpointGTID = p.File, p.Pos, p.GTID
	j.BlockingDDL = ""
	j.Status = "initializing"
	launchIncremental(j, src, dst)
	c.JSON(200, gin.H{"message": "DDL 已确认，任务已恢复"})
}
