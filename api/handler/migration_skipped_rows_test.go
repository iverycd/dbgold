package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestExportDataMigrationSkippedRows(t *testing.T) {
	migrationHandlerTestDB(t)
	require.NoError(t, store.DB.AutoMigrate(&store.DataMigrationSkippedRow{}))
	for id, src := range map[string]string{"job": "mysql", "other": "mysql", "empty": "mysql", "oracle": "oracle", "postgres": "postgres"} {
		require.NoError(t, store.CreateDataMigrationJob(&store.DataMigrationJob{
			JobID: id, OwnerID: 7, SrcDBType: src, DstDBType: "gbase8a", Status: "done",
		}))
	}
	ctx := t.Context()
	save := gbase8aSkippedRowsSaver("job")
	rows := make([]datamigrate.GBase8aSkippedRow, 523)
	for i := range rows {
		rows[i] = datamigrate.GBase8aSkippedRow{
			Table: "orders", Partition: "p1", Row: int64(i + 1),
			Values: map[string]string{"amount": "18446744073709551615", "n": "-9223372036854775808"},
			Key:    map[string]string{"id": strconv.Itoa(i), "note": "a\n\"b\""},
		}
	}
	rows[0].Key = nil
	require.NoError(t, save(ctx, rows[:10]))
	require.NoError(t, gbase8aSkippedRowsSaver("other")(ctx, rows[:1]))
	require.NoError(t, save(ctx, rows[10:]))
	download := func(jobID string, userID uint, role string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		c.Params = gin.Params{{Key: "jobID", Value: jobID}}
		c.Set("userID", userID)
		c.Set("role", role)
		ExportDataMigrationSkippedRows(c)
		return rec
	}
	owner := download("job", 7, "user")
	require.Equal(t, http.StatusOK, owner.Code)
	require.Equal(t, "no-store", owner.Header().Get("Cache-Control"))
	require.Equal(t, "application/x-ndjson", owner.Header().Get("Content-Type"))
	require.Contains(t, owner.Header().Get("Content-Disposition"), "attachment")
	require.Contains(t, owner.Header().Get("Content-Disposition"), ".ndjson")
	lines := strings.Split(strings.TrimSuffix(owner.Body.String(), "\n"), "\n")
	require.Len(t, lines, len(rows))
	for i, line := range lines {
		var got datamigrate.GBase8aSkippedRow
		require.NoError(t, json.Unmarshal([]byte(line), &got))
		require.Equal(t, rows[i], got)
	}
	admin := download("job", 9, "admin")
	require.Equal(t, http.StatusOK, admin.Code)
	require.Equal(t, owner.Body.String(), admin.Body.String())
	for _, id := range []string{"oracle", "postgres"} {
		require.NoError(t, gbase8aSkippedRowsSaver(id)(ctx, rows[:1]))
		require.Equal(t, lines[0]+"\n", download(id, 7, "user").Body.String())
		require.Equal(t, http.StatusOK, download(id, 9, "admin").Code)
		require.Equal(t, http.StatusNotFound, download(id, 8, "user").Code)
	}
	for _, denied := range []*httptest.ResponseRecorder{
		download("job", 8, "user"), download("missing", 7, "user"), download("empty", 7, "user"),
	} {
		require.Equal(t, http.StatusNotFound, denied.Code)
		require.NotContains(t, denied.Body.String(), "18446744073709551615")
		require.Empty(t, denied.Header().Get("Content-Disposition"))
	}
	// Incomplete jobs keep the details already committed, even on cancellation.
	for _, status := range []string{"failed", "cancelled"} {
		require.NoError(t, store.DB.Model(&store.DataMigrationJob{}).Where("job_id = ?", "other").Update("status", status).Error)
		partial := download("other", 7, "user")
		require.Equal(t, http.StatusOK, partial.Code)
		require.Equal(t, lines[0]+"\n", partial.Body.String())
	}
	require.NoError(t, store.DB.Migrator().DropTable(&store.DataMigrationSkippedRow{}))
	require.Error(t, save(ctx, rows[:1]))
	require.Equal(t, http.StatusInternalServerError, download("job", 7, "user").Code)
}

func TestFinishDataMigrationGBase8aSkippedRows(t *testing.T) {
	migrationHandlerTestDB(t)
	require.NoError(t, store.DB.AutoMigrate(&store.DataMigrationReport{}))
	for _, tc := range []struct {
		name, status, outcome string
	}{
		{"skipped", "done", "warning"},
		{"cancelled", "cancelled", ""},
		{"index failed", "failed", ""},
		{"incomplete details", "failed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &store.DataMigrationJob{JobID: tc.name, Status: "running", OwnerID: 1, SrcDBType: "mysql", DstDBType: "gbase8a", MigrateContent: "both"}
			require.NoError(t, store.CreateDataMigrationJob(job))
			report := datamigrate.MigrationReport{
				Tables: datamigrate.CategoryReport{Total: 1, Success: 1},
				Data:   datamigrate.CategoryReport{Total: 1, Incomplete: 1},
				PartitionMigration: &datamigrate.PartitionPreflight{
					SourceType: "mysql", TargetType: "gbase8a", Ready: true, CanStart: true,
					Tables: []*datamigrate.PartitionTableResult{{
						SourceTable: "orders", TargetTable: "orders", Status: "incomplete", CommittedRows: 2, SkippedRows: 1,
					}},
				},
				RowCounts: []datamigrate.TableRowCount{{Table: "orders", Src: 3, Dst: 2, Match: false}},
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch tc.name {
			case "cancelled":
				cancel()
			case "index failed":
				report.Indexes = datamigrate.CategoryReport{Total: 1, Failed: 1}
			case "incomplete details":
				report.PartitionMigration.Tables[0].SkipDetailsIncomplete = true
			}
			finishDataMigration(ctx, job, report)
			saved, err := store.GetDataMigrationJob(job.JobID)
			require.NoError(t, err)
			require.Equal(t, tc.status, saved.Status)
			require.Equal(t, tc.outcome, saved.Outcome)
			if tc.outcome == "warning" {
				require.Contains(t, saved.Summary, "跳过 1 行")
				require.Equal(t, report.GBase8aSkipWarning(), saved.Summary)
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				streamDataMigrationLogs(c, saved, nil, dataMigrationHeartbeatInterval)
				require.Contains(t, rec.Body.String(), "data:[WARN] "+saved.Summary)
				require.NotContains(t, rec.Body.String(), "[ERROR]")
			}
		})
	}
	warnings := taskListRequest(ListDataMigrationJobs, "/jobs?status=warning")
	require.Equal(t, http.StatusOK, warnings.Code)
	var page store.PageResult[store.DataMigrationJobWithConn]
	require.NoError(t, json.Unmarshal(warnings.Body.Bytes(), &page))
	require.Len(t, page.Items, 1)
	require.Equal(t, "skipped", page.Items[0].JobID)
	require.Contains(t, page.Items[0].Summary, "跳过 1 行")
	regular := taskListRequest(ListDataMigrationJobs, "/jobs?status=done")
	require.Equal(t, http.StatusOK, regular.Code)
	require.NoError(t, json.Unmarshal(regular.Body.Bytes(), &page))
	require.Empty(t, page.Items)
}
