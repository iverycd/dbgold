package datamigrate

import (
	"encoding/json"
	"errors"
	"testing"

	"dbgold/datamigrate/damengnative"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/validation"
	"github.com/stretchr/testify/require"
)

func TestRoutineWarningRequiresCompletedTableMigration(t *testing.T) {
	ok := CategoryReport{Total: 1, Success: 1}
	for _, tc := range []struct {
		name, mode string
		change     func(*MigrationReport)
		warning    bool
	}{
		{"schema only", "schema_only", func(r *MigrationReport) { r.Data.Success = 0 }, true},
		{"data only", "data_only", func(r *MigrationReport) { r.Tables.Success = 0 }, true},
		{"no matching table", "both", func(r *MigrationReport) { r.Tables, r.Data = CategoryReport{}, CategoryReport{} }, false},
		{"table", "both", func(r *MigrationReport) { r.Tables.Failed++ }, false},
		{"data", "both", func(r *MigrationReport) { r.Data.Failed++ }, false},
		{"incomplete", "both", func(r *MigrationReport) { r.Data.Total++ }, false},
		{"index", "both", func(r *MigrationReport) { r.Indexes.Failed++ }, false},
		{"constraint", "both", func(r *MigrationReport) { r.Constraints.Failed++ }, false},
		{"trigger", "both", func(r *MigrationReport) { r.Triggers.Failed++ }, false},
		{"trigger inventory error", "both", func(r *MigrationReport) { r.Triggers.Total = -1 }, false},
		{"trigger inventory only", "both", func(r *MigrationReport) { r.Triggers.Total = 3 }, true},
		{"distribution error", "both", func(r *MigrationReport) {
			r.RepairManifest = &RepairManifest{Objects: []repair.Object{{Kind: "distribution", Status: "failed", Error: "rejected"}}}
		}, false},
		{"unverified existing table", "data_only", func(r *MigrationReport) {
			r.RepairManifest = &RepairManifest{Objects: []repair.Object{{Kind: "table", Status: "unknown", DataStatus: "succeeded"}}}
		}, true},
		{"preflight", "both", func(r *MigrationReport) { r.PGFamilyPreflight = &PGFamilyPreflight{Ready: false} }, false},
		{"row count", "both", func(r *MigrationReport) { r.RowCounts = []TableRowCount{{Match: false}} }, false},
		{"data issue", "both", func(r *MigrationReport) { r.DataIssues = []DataIssue{{Kind: rowCountError}} }, false},
		{"validation", "both", func(r *MigrationReport) { r.DataValidation = &validation.Report{Status: validation.StatusMismatch} }, false},
		{"owner or commit", "both", func(r *MigrationReport) { r.Functions.Items[0].Stage = "execute" }, false},
		{"dependency", "both", func(r *MigrationReport) { r.Functions.Items[0].Stage = "dependency" }, false},
		{"missing details", "both", func(r *MigrationReport) { r.Functions.Items = nil }, false},
		{"interrupted", "both", func(r *MigrationReport) { r.Functions.Items[0].DriverError = &failure.DriverError{SQLState: "57014"} }, false},
		{"compatibility metadata", "both", func(r *MigrationReport) {
			r.CompatibilityFunctions = &target.CompatibilityFunctionsReport{Total: 1, Failed: 1, Items: []target.CompatibilityFunctionResult{
				{Name: "proc", Kind: "procedure", Status: "failed", DDL: "CREATE PROCEDURE proc", Error: "catalog unavailable"},
			}}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := MigrationReport{Tables: ok, Data: ok, Functions: &CategoryReport{
				Total: 1, Failed: 1, Items: []ObjectResult{{Name: "f()", Stage: "create", Error: "syntax error"}},
			}}
			tc.change(&report)
			require.Equal(t, tc.warning, report.RoutineCreationWarning(tc.mode) != "")
			require.True(t, report.HasFailures())
		})
	}
}

func TestNativeRoutineFailureStages(t *testing.T) {
	const create = `CREATE PROCEDURE "Dst"."P" AS BEGIN NULL; END;`
	const compile = `ALTER PROCEDURE "Dst"."P" COMPILE`
	for _, tc := range []struct{ name, failedSQL, verificationStage, stage string }{
		{"create", create, "", "create"},
		{"compile", compile, "", "compile"},
		{"invalid after commit", "", "compile", "compile"},
		{"catalog error", "", "metadata", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, reader, writer := nativeTestMigrator(Config{CaptureRepair: true, Mode: "all", Content: "both"})
			reader.snapshot.Objects = append(reader.snapshot.Objects, damengnative.Object{
				ID: "proc", Kind: "procedure", Name: "P", Schema: "Src",
				Units:      []damengnative.Unit{{SQL: `CREATE PROCEDURE "Src"."P" AS BEGIN NULL; END;`, Phase: "after_data"}},
				CompileSQL: `ALTER PROCEDURE "Src"."P" COMPILE`,
			})
			if tc.failedSQL != "" {
				writer.executeErrors = map[string]error{tc.failedSQL: errors.New("rejected SQL")}
			} else {
				writer.verifyIssues = []damengnative.Issue{{ObjectID: "proc", Kind: "procedure", Name: "P", Severity: "error", Stage: tc.verificationStage, Reason: "verification error"}}
			}
			report := m.Run(t.Context())
			require.True(t, report.HasFailures())
			if tc.stage == "" {
				require.Empty(t, report.RoutineCreationWarning("both"))
				return
			}
			before, err := json.Marshal(report)
			require.NoError(t, err)
			require.Equal(t, "1 个存储过程创建失败", report.RoutineCreationWarning("both"))
			after, err := json.Marshal(report)
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.Len(t, report.NativeSchema.Categories, 1)
			require.Equal(t, tc.stage, report.NativeSchema.Categories[0].Items[0].Stage)
			if tc.stage == "compile" {
				require.Contains(t, report.NativeSchema.Categories[0].Items[0].DDL, compile)
			}
			for _, o := range report.RepairManifest.Objects {
				if o.ID == "proc" {
					require.Equal(t, "failed", o.OriginalStatus)
					require.Equal(t, tc.failedSQL == "", o.AllUnitsSucceeded())
				}
			}
		})
	}
}
