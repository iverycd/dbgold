package store

import (
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Each row stores a delta. A normal sample, final sample, and a resumed
// execution may all fall in the same five-second bucket.
type MetricSample struct {
	Bucket     int64  `gorm:"primaryKey;autoIncrement:false;index:metric_time,priority:2;index:metric_owner_time,priority:2;index:metric_job_time,priority:2"`
	JobID      string `gorm:"primaryKey;index:metric_job_time,priority:1"`
	Seconds    int64  `gorm:"primaryKey;autoIncrement:false;index:metric_time,priority:1"`
	OwnerID    uint   `gorm:"not null;index:metric_owner_time,priority:1"`
	RowDelta   int64
	ByteDelta  int64
	LagSeconds *int64
}

// Keep the lifetime counter separate from the finite trend retention window.
type MetricTotal struct {
	JobID                          string `gorm:"primaryKey"`
	OwnerID                        uint   `gorm:"index"`
	Kind                           string
	Stage                          string
	CurrentTable                   string
	Done, Total                    int
	RowCount, ByteCount, TotalRows int64
	UpdatedUnix                    int64 `gorm:"index"`
	// Legacy duration-only snapshots. New samples use MetricCopy.
	SlowJSON  string
	LongestMS int64
}

const copyRetention = 24 * time.Hour

// A copy retains its own last active time even while the rest of the job
// continues (e.g. CDC after the initial load). Only legacy counters are NULL.
type MetricCopy struct {
	CopyID      string `gorm:"primaryKey"`
	OwnerID     uint   `gorm:"not null;index:copy_owner_duration,priority:1;index:copy_owner_rows,priority:1;index:copy_owner_bytes,priority:1"`
	JobID       string
	Kind        string
	Table       string `gorm:"column:table_name"`
	DurationMS  int64  `gorm:"index;index:copy_owner_duration,priority:2"`
	Rows        *int64 `gorm:"column:row_count;index;index:copy_owner_rows,priority:2"`
	Bytes       *int64 `gorm:"column:byte_count;index;index:copy_owner_bytes,priority:2"`
	UpdatedUnix int64  `gorm:"index"`
}

type MetricUpdate struct {
	MetricTotal
	LagSeconds *int64
	Copies     []MetricCopy
}

func saveCopies(tx *gorm.DB, copies []MetricCopy) error {
	if len(copies) == 0 {
		return nil
	}
	// Absolute snapshots, including a possible final update in the same second.
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "copy_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"duration_ms", "row_count", "byte_count", "updated_unix"}),
		Where:     clause.Where{Exprs: []clause.Expression{gorm.Expr("excluded.updated_unix >= metric_copies.updated_unix")}},
	}).CreateInBatches(&copies, 100).Error
}

func legacyCopies(job MetricTotal) []MetricCopy {
	var entries []struct {
		Table      string `json:"table"`
		DurationMS int64  `json:"duration_ms"`
	}
	if json.Unmarshal([]byte(job.SlowJSON), &entries) != nil {
		return nil
	}
	copies := make([]MetricCopy, 0, len(entries))
	for i, entry := range entries {
		if entry.Table == "" {
			continue
		}
		copies = append(copies, MetricCopy{
			CopyID: fmt.Sprintf("legacy:%s:%d", job.JobID, i), JobID: job.JobID, OwnerID: job.OwnerID,
			Kind: job.Kind, Table: entry.Table, DurationMS: entry.DurationMS, UpdatedUnix: job.UpdatedUnix,
		})
	}
	return copies
}

// Freeze the only timestamp available for pre-upgrade records before another
// execution of the same job can refresh it. Drain the legacy fields atomically
// so a restart cannot bring expired records back into the rankings.
func migrateSlowTables(now time.Time) error {
	cutoff := now.Add(-copyRetention).Unix()
	return DB.Transaction(func(tx *gorm.DB) error {
		var jobs []MetricTotal
		q := tx.Select("job_id,owner_id,kind,updated_unix,slow_json").Where("slow_json <> ''")
		return q.FindInBatches(&jobs, 100, func(batch *gorm.DB, _ int) error {
			ids := make([]string, 0, len(jobs))
			var copies []MetricCopy
			for _, job := range jobs {
				ids = append(ids, job.JobID)
				if job.UpdatedUnix >= cutoff {
					copies = append(copies, legacyCopies(job)...)
				}
			}
			if err := saveCopies(batch, copies); err != nil {
				return err
			}
			return batch.Model(&MetricTotal{}).Where("job_id IN ?", ids).Updates(map[string]any{"slow_json": "", "longest_ms": 0}).Error
		}).Error
	})
}

func SaveMetricUpdates(updates []MetricUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		for _, u := range updates {
			item := MetricSample{JobID: u.JobID, OwnerID: u.OwnerID, Bucket: u.UpdatedUnix / 5 * 5, Seconds: 5, RowDelta: u.RowCount, ByteDelta: u.ByteCount, LagSeconds: u.LagSeconds}
			if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "bucket"}, {Name: "job_id"}, {Name: "seconds"}}, DoUpdates: clause.Assignments(map[string]any{
				"row_delta": gorm.Expr("row_delta + excluded.row_delta"), "byte_delta": gorm.Expr("byte_delta + excluded.byte_delta"),
				"lag_seconds": gorm.Expr("coalesce(excluded.lag_seconds,lag_seconds)"),
			})}).Create(&item).Error; err != nil {
				return err
			}
			values := map[string]any{"row_count": gorm.Expr("row_count + excluded.row_count"), "byte_count": gorm.Expr("byte_count + excluded.byte_count")}
			for _, k := range []string{"stage", "current_table", "done", "total", "total_rows", "updated_unix"} {
				values[k] = gorm.Expr("excluded." + k)
			}
			if u.SlowJSON != "" {
				u.Copies = append(u.Copies, legacyCopies(u.MetricTotal)...)
				u.SlowJSON, u.LongestMS = "", 0
			}
			if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "job_id"}}, DoUpdates: clause.Assignments(values)}).Create(&u.MetricTotal).Error; err != nil {
				return err
			}
			if err := saveCopies(tx, u.Copies); err != nil {
				return err
			}
		}
		return nil
	})
}

// Compact closed minutes only. Insertion and deletion share a transaction so
// repeated starts cannot double-count the same samples.
func CompactMetrics(now time.Time) error {
	copyCutoff := now.Add(-copyRetention).Unix()
	cutoff := now.Add(-24*time.Hour).Unix() / 60 * 60
	end := now.Add(-30 * 24 * time.Hour).Unix()
	return DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("updated_unix < ?", copyCutoff).Delete(&MetricCopy{}).Error; err != nil {
			return err
		}
		if err := tx.Exec("DELETE FROM metric_samples WHERE bucket < ?", end).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO metric_samples (bucket,job_id,seconds,owner_id,row_delta,byte_delta,lag_seconds)
  SELECT bucket / 60 * 60,job_id,60,owner_id,sum(row_delta),sum(byte_delta),max(lag_seconds)
  FROM metric_samples WHERE seconds = 5 AND bucket < ?
  GROUP BY owner_id, job_id, bucket / 60
  ON CONFLICT (bucket, job_id, seconds) DO UPDATE SET
    row_delta = row_delta + excluded.row_delta, byte_delta = byte_delta + excluded.byte_delta,
    lag_seconds = CASE WHEN lag_seconds IS NULL THEN excluded.lag_seconds WHEN excluded.lag_seconds IS NULL THEN lag_seconds ELSE max(lag_seconds,excluded.lag_seconds) END`, cutoff).Error; err != nil {
			return err
		}
		return tx.Exec("DELETE FROM metric_samples WHERE seconds = 5 AND bucket < ?", cutoff).Error
	})
}

type MetricPoint struct {
	Bucket     int64  `json:"bucket"`
	Rows       int64  `json:"rows"`
	Bytes      int64  `json:"bytes"`
	LagSeconds *int64 `json:"lag_seconds"`
}

func metricScope(query *gorm.DB, owner uint, admin bool) *gorm.DB {
	if !admin {
		return query.Where("owner_id = ?", owner)
	}
	return query
}

// Rows/bytes are totals in each time bin. Missing bins stay absent and
// a missing CDC measurement stays NULL rather than implying zero lag.
func MetricTrend(owner uint, admin bool, jobID string, from, to, step int64) ([]MetricPoint, error) {
	points := []MetricPoint{}
	q := metricScope(DB.Model(&MetricSample{}), owner, admin).Where("bucket >= ? AND bucket <= ?", from, to)
	if jobID != "" {
		q = q.Where("job_id = ?", jobID)
	}
	bins := q.Select("bucket / ? * ? AS bin, row_delta, byte_delta, lag_seconds", step, step)
	err := DB.Table("(?) AS s", bins).Select("bin AS bucket, sum(row_delta) AS rows, sum(byte_delta) AS bytes, max(lag_seconds) AS lag_seconds").
		Group("bin").Order("bin").Scan(&points).Error
	return points, err
}

// TaskTransfer holds lifetime totals even after the chart window has expired.
// A task outside the caller's scope is indistinguishable from one without data.
type TaskTransfer struct {
	Rows  int64 `json:"rows"`
	Bytes int64 `json:"bytes"`
}

func LoadTaskTransfer(owner uint, admin bool, jobID string) (*TaskTransfer, error) {
	var result TaskTransfer
	q := metricScope(DB.Model(&MetricTotal{}), owner, admin).Where("job_id = ?", jobID).
		Select("row_count AS rows, byte_count AS bytes").Scan(&result)
	if q.Error != nil || q.RowsAffected == 0 {
		return nil, q.Error
	}
	return &result, nil
}
