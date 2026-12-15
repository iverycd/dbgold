package handler

import (
	"context"
	"encoding/json"
	"testing"

	"dbgold/datamigrate"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/target"
	"dbgold/store"
	"github.com/stretchr/testify/require"
)

func TestFinishDataMigrationRoutineWarnings(t *testing.T) {
	migrationHandlerTestDB(t)
	require.NoError(t, store.DB.AutoMigrate(&store.DataMigrationReport{}))
	created := datamigrate.CategoryReport{Total: 1, Success: 1}
	functions := &datamigrate.CategoryReport{Total: 2, Failed: 2, Items: []datamigrate.ObjectResult{
		{Name: "f(int)", Stage: "create", DDL: "CREATE FUNCTION f(int)", Error: "syntax error", DriverError: &failure.DriverError{SQLState: "42601", Message: "syntax error"}},
		{Name: "f(text)", Stage: "create", DDL: "CREATE FUNCTION f(text)", Error: "permission denied"},
	}}
	procedures := &datamigrate.CategoryReport{Total: 1, Failed: 1, Items: []datamigrate.ObjectResult{
		{Name: "p()", Stage: "create", DDL: "CREATE PROCEDURE p()", Error: "invalid definition"},
	}}
	compatibility := &target.CompatibilityFunctionsReport{Total: 3, Failed: 2, Success: 1, Items: []target.CompatibilityFunctionResult{
		{Name: "get_uuid", Status: "failed", Stage: "create", Error: "error"},
		{Name: "proc", Kind: "procedure", Status: "failed", Stage: "compile", Error: "invalid"},
		{Name: "reuse", Kind: "function", Status: "reused"},
	}}
	for _, tc := range []struct {
		name, batch, objects  string
		cancelled, mixed      bool
		functions, procedures *datamigrate.CategoryReport
		compatibility         *target.CompatibilityFunctionsReport
		status, summary       string
	}{
		{name: "success", status: "done"},
		{name: "functions", functions: functions, status: "done", summary: "2 个函数创建失败"},
		{name: "procedures", procedures: procedures, status: "done", summary: "1 个存储过程创建失败"},
		{name: "batch", batch: "batch-1", functions: functions, procedures: procedures, compatibility: compatibility, status: "done", summary: "2 个存储过程、3 个函数创建失败"},
		{name: "mixed", functions: functions, mixed: true, status: "failed"},
		{name: "cancelled", procedures: procedures, cancelled: true, status: "cancelled"},
		{name: "objects", objects: "functions", functions: functions, status: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &store.DataMigrationJob{JobID: tc.name, Status: "running", OwnerID: 1, BatchID: tc.batch, MigrateContent: "both", MigrateObjects: tc.objects}
			require.NoError(t, store.CreateDataMigrationJob(job))
			report := datamigrate.MigrationReport{Tables: created, Data: created, Functions: tc.functions, Procedures: tc.procedures, CompatibilityFunctions: tc.compatibility}
			if tc.mixed {
				report.Views.Failed = 1
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancelled {
				cancel()
			}
			original, err := json.Marshal(report)
			require.NoError(t, err)
			finishDataMigration(ctx, job, report)
			detail, err := store.GetDataMigrationJobWithConn(job.JobID)
			require.NoError(t, err)
			require.NotNil(t, detail.FinishedAt)
			require.Equal(t, tc.status, detail.Status)
			require.Equal(t, tc.summary, detail.Summary)
			if tc.summary != "" {
				require.Equal(t, "warning", detail.Outcome)
			} else {
				require.Empty(t, detail.Outcome)
			}
			saved, err := store.GetDataMigrationReport(job.JobID)
			require.NoError(t, err)
			require.JSONEq(t, string(original), saved.ReportJSON)
		})
	}
}
