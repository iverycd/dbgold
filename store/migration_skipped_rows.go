package store

import (
	"context"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// RowJSON is one compact NDJSON record. Keep the full set outside the
// migration report so opening the report never loads all skipped rows.
type DataMigrationSkippedRow struct {
	ID      uint64 `gorm:"primaryKey;autoIncrement;index:idx_skipped_rows_job_cursor,priority:2"`
	JobID   string `gorm:"not null;index:idx_skipped_rows_job_cursor,priority:1"`
	RowJSON string `gorm:"type:text;not null"`
}

// Parallel table workers share SQLite's single writer.
var skippedRowsWriter sync.Mutex

func AppendDataMigrationSkippedRows(ctx context.Context, rows []DataMigrationSkippedRow) error {
	if len(rows) == 0 {
		return nil
	}
	skippedRowsWriter.Lock()
	defer skippedRowsWriter.Unlock()
	// Keep source keys and values out of SQL error logs. CreateInBatches
	// wraps all statements for one callback in a single transaction.
	return DB.WithContext(ctx).Session(&gorm.Session{Logger: logger.Discard}).CreateInBatches(&rows, 250).Error
}

func ListDataMigrationSkippedRows(ctx context.Context, jobID string, afterID uint64, limit int) ([]DataMigrationSkippedRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	var rows []DataMigrationSkippedRow
	err := DB.WithContext(ctx).Where("job_id = ? AND id > ?", jobID, afterID).
		Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}
