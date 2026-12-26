package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"dbgold/datamigrate/cdc"
	"dbgold/store"
	gomysql "github.com/go-mysql-org/go-mysql/mysql"
)

// Normalize before both preflight and submission. A full snapshot determines
// its own start, even if an older form sent stale manual fields.
func normalizeIncrementalStart(req *incrementalRequest) error {
	if req.StartMode == "full_then_cdc" {
		req.StartGTID, req.StartFile, req.StartPosition, req.PositionMode = "", "", 0, "auto"
		return nil
	}
	switch req.PositionMode {
	case "", "auto", "file", "gtid":
	default:
		return fmt.Errorf("未知增量位点模式 %q", req.PositionMode)
	}
	req.StartGTID = strings.TrimSpace(req.StartGTID)
	req.StartFile = strings.TrimSpace(req.StartFile)
	switch {
	case req.StartGTID != "" && req.StartFile == "" && req.StartPosition == 0 && req.PositionMode != "file":
		set, err := gomysql.ParseGTIDSet(gomysql.MySQLFlavor, req.StartGTID)
		if err != nil || set.String() == "" {
			return fmt.Errorf("GTID 格式错误，请核对增量起点")
		}
		req.PositionMode = "gtid"
		req.StartGTID = set.String()
	case req.StartGTID == "" && req.StartFile != "" && req.StartPosition >= 4 && req.PositionMode != "gtid":
		req.PositionMode = "file"
	default:
		return fmt.Errorf("仅增量模式必须且只能提供与所选模式一致的 GTID 或 file/position，文件偏移须至少为 4")
	}
	return nil
}

func bindCreatedTables(review *cdc.BootstrapReview, created map[string]int64) {
	for i, issue := range review.ExcludedTables {
		review.ExcludedTables[i].ObjectID = created[issue.Table]
	}
	review.ManifestHash = cdc.HashBootstrapManifest(review.BootstrapRecord)
}

// Run only before the first checkpoint. A failed historical scan cannot be
// resumed from a local position or block the next verified attempt.
func checkIncrementalHistory(ctx context.Context, j *store.IncrementalMigrationJob, src, dst *store.Connection) (result error) {
	cfg := configFromIncremental(j, src, dst)
	appendIncrementalLifecycleLog(j.JobID, "checking_history", "info", "正在核验历史 binlog，尚未写入业务数据")
	defer func() {
		if result == nil || ctx.Err() != nil {
			return
		}
		appendIncrementalLifecycleLog(j.JobID, "checking_history", "error", result.Error())
		changed, err := store.UpdateIncrementalJobIfStatus(j.JobID, []string{"initializing"}, map[string]any{"bootstrap_state": "history_failed", "status": "failed", "phase": "failed", "last_error": result.Error(), "summary": "历史核验失败，请核对起点并重新提交"})
		if err == nil && changed {
			releaseIncrementalTarget(ctx, j, src, dst)
		}
	}()
	if err := cdc.ValidatePositionAvailable(ctx, cfg, cfg.Start); err != nil {
		return err
	}
	var last time.Time
	snapshot, err := cdc.CaptureSourceSchemaWithProgress(ctx, cfg, cfg.Start, func(at, head cdc.Position) {
		if time.Since(last) < time.Second {
			return
		}
		last = time.Now()
		_ = store.UpdateIncrementalJob(j.JobID, map[string]any{"history_progress": fmt.Sprintf("%s:%d → %s:%d", at.File, at.Pos, head.File, head.Pos)})
	})
	if err != nil {
		return err
	}
	tables, err := snapshot.TableInfos(cfg.SourceDatabase, cfg.TableNames)
	if err != nil {
		return err
	}
	tables, err = cdc.ResolveLocatorStrategies(ctx, cfg, tables)
	if err != nil {
		return fmt.Errorf("初始化行定位策略失败: %w", err)
	}
	locators := cdc.LocatorStrategiesFromTables(tables)
	encoded, err := json.Marshal(locators)
	if err != nil {
		return err
	}
	j.LocatorStrategiesJSON = string(encoded)
	p, u, f := locatorStrategyCounts(locators)
	fields := map[string]any{"phase": "initializing", "history_progress": "已通过", "summary": "历史核验通过，正在初始化检查点", "locator_strategies_json": string(encoded), "primary_locator_count": p, "unique_locator_count": u, "full_row_locator_count": f}
	if err = applySourceSchemaFields(j, snapshot, fields); err != nil {
		return err
	}
	if err = store.UpdateIncrementalJob(j.JobID, fields); err != nil {
		return err
	}
	appendIncrementalLifecycleLog(j.JobID, "checking_history", "done", "历史核验通过")
	return nil
}
