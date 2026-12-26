package handler

import (
	"context"
	"log/slog"
	"time"

	"dbgold/datamigrate/cdc"
	"dbgold/store"
)

// Keep the last observed timestamps while withdrawing stale health claims.
// This is also used by API clients that do not refresh the UI clock.
func expireIncrementalProbe(j *store.IncrementalMigrationJob, now time.Time) {
	switch j.Status {
	case "running", "catching_up":
		if j.LastProbeAt == nil || now.Sub(*j.LastProbeAt) > 15*time.Second {
			j.CaughtUp = false
			j.LagSeconds = -1
			j.Summary = "进度探测已过期，请检查源端复制连接和目标锁等待"
		}
	case "reconnecting", "pausing", "failed", "paused_manual", "paused_restart", "paused_ddl", "paused_row_conflict", "cutover_blocked":
		j.CaughtUp = false
		j.LagSeconds = -1
	}
}

// Run separately from metrics sampling. No dashboard refresh should ever
// connect to the business databases, or wait for an unreachable source.
func StartIncrementalLogMonitor(parent context.Context) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				jobs, err := store.IncrementalLogProbes()
				if err != nil {
					slog.Warn("查询增量日志监测任务失败", "error", err)
					continue
				}
				for _, job := range jobs {
					if ctx.Err() != nil {
						return
					}
					probeLogAvailability(ctx, job)
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}

func probeLogAvailability(parent context.Context, j store.IncrementalMigrationJob) {
	start := cdc.Position{File: j.PendingFile, Pos: j.PendingPos, GTID: j.PendingGTID}
	since := j.CreatedAt
	if j.Status == "catching_up" || j.Status == "reconnecting" {
		start = cdc.Position{File: j.CheckpointFile, Pos: j.CheckpointPos, GTID: j.CheckpointGTID}
		if j.LastEventAt != nil {
			since = *j.LastEventAt
		}
	}
	if start.File == "" && start.GTID == "" {
		return
	}
	src, err := store.GetConnection(j.SrcConnID)
	if err != nil {
		return
	}
	src.Database = j.SrcDatabase
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	err = cdc.ValidatePositionAvailable(ctx, cdc.Config{SourceDSN: buildDSN(src), SourceUUID: j.SourceUUID}, start)
	if parent.Err() != nil {
		return
	}
	message, level := "最近核验时所需 binlog 可读", "info"
	if err != nil {
		message, level = "所需 binlog 无法确认，请检查源连接、实例标识和日志清理情况", "warn"
	} else if j.BinlogRetentionSecs != nil && *j.BinlogRetentionSecs > 0 && !since.IsZero() && time.Since(since).Seconds() >= float64(*j.BinlogRetentionSecs)*0.8 {
		message, level = "所需 binlog 仍可读，等待时间已接近日志保留周期，请检查日志剩余时间", "warn"
	}
	changed, err := store.UpdateIncrementalJobIfStatus(j.JobID, []string{j.Status}, map[string]any{"log_availability": message, "log_checked_at": time.Now()})
	if err != nil {
		slog.Warn("保存增量日志探测失败", "job", j.JobID, "error", err)
		return
	}
	if changed && message != j.LogAvailability {
		appendIncrementalLifecycleLog(j.JobID, "cdc", level, message)
	}
}
