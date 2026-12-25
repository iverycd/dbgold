package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"mime"
	"net/http"

	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/gin-gonic/gin"
)

func gbase8aSkippedRowsSaver(jobID string) func(context.Context, []datamigrate.GBase8aSkippedRow) error {
	return func(ctx context.Context, rows []datamigrate.GBase8aSkippedRow) error {
		records := make([]store.DataMigrationSkippedRow, len(rows))
		for i, row := range rows {
			body, err := json.Marshal(row)
			if err != nil {
				return err
			}
			records[i] = store.DataMigrationSkippedRow{JobID: jobID, RowJSON: string(body)}
		}
		return store.AppendDataMigrationSkippedRows(ctx, records)
	}
}

// ExportDataMigrationSkippedRows streams the saved details without parsing
// decimal strings or keeping a SQLite cursor open during network writes.
func ExportDataMigrationSkippedRows(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	job := ownedMigrationReportJob(c)
	if job == nil {
		return
	}
	if !isGBase8aPair(job.SrcDBType, job.DstDBType) || job.Status == "running" {
		c.JSON(http.StatusNotFound, gin.H{"error": "没有可导出的越界行明细"})
		return
	}
	ctx := c.Request.Context()
	const pageSize = 250
	var cursor uint64
	for {
		rows, err := store.ListDataMigrationSkippedRows(ctx, job.JobID, cursor, pageSize)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("读取越界行明细失败", "job_id", job.JobID, "err", err)
				if !c.Writer.Written() {
					c.JSON(http.StatusInternalServerError, gin.H{"error": "读取越界行明细失败"})
				}
			}
			return
		}
		if cursor == 0 {
			if len(rows) == 0 {
				c.JSON(http.StatusNotFound, gin.H{"error": "没有可导出的越界行明细"})
				return
			}
			c.Header("Content-Type", "application/x-ndjson")
			c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": "migration-" + job.JobID + "-skipped-rows.ndjson"}))
		}
		for _, row := range rows {
			if _, err := c.Writer.WriteString(row.RowJSON + "\n"); err != nil {
				return
			}
			cursor = row.ID
		}
		if len(rows) < pageSize {
			return
		}
	}
}
