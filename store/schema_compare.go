package store

import (
	"context"
	"time"

	"gorm.io/gorm"
)

const SchemaCompareKind = "schema-compare"

// A directory entry in the job report refers to an immutable table or change
// snapshot by key. Opening one table never reads the other tables' definitions.
type SchemaComparisonDetail struct {
	JobID string `gorm:"primaryKey"`
	Key   string `gorm:"primaryKey"`
	Data  []byte `gorm:"not null"`
}

func SchemaComparisonDetailData(jobID, key string, owner uint, admin bool) ([]byte, error) {
	jobs := analysisScope(SchemaCompareKind, owner, admin).
		Select("job_id").Where("job_id = ? AND status = ?", jobID, "done")
	var row SchemaComparisonDetail
	err := DB.Where("job_id IN (?) AND key = ?", jobs, key).Take(&row).Error
	return row.Data, err
}

// FinishSchemaComparison publishes the directory and all the detail rows in
// one transaction. A stale worker cannot overwrite an interrupted job.
func FinishSchemaComparison(ctx context.Context, job *AnalysisJob, details []SchemaComparisonDetail) error {
	return sensitiveWrite(DB.WithContext(ctx)).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&AnalysisJob{}).Where("job_id = ? AND kind = ? AND status = ?", job.JobID, SchemaCompareKind, "running").
			Updates(map[string]any{
				"status": "done", "stage": "已完成", "done": job.Done, "total": job.Total,
				"summary": job.Summary, "outcome": job.Outcome, "report_json": job.ReportJSON, "finished_at": time.Now(),
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		if len(details) == 0 {
			return nil
		}
		// Three parameters per row, also safe on SQLite builds limited to 999.
		return tx.CreateInBatches(details, 200).Error
	})
}
