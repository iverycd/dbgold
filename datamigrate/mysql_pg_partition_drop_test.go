package datamigrate

import (
	"testing"

	"dbgold/datamigrate/dialect"
	"github.com/stretchr/testify/require"
)

func TestMySQLPGPartitionRestrictTableDrop(t *testing.T) {
	for _, mode := range []string{"all", "exclude"} {
		for _, content := range []string{"both", "schema_only"} {
			t.Run(mode+"/"+content, func(t *testing.T) {
				m, r, w := newPartitionFlow(t, "Root")
				m.cfg.Mode, m.cfg.Content = mode, content
				if mode == "exclude" {
					r.tables = append(r.tables, "Ignored")
					m.cfg.Filter = "Ignored"
				}
				r.specs["Root"] = partitionFlowSpec()
				m.cfg.RestrictTableDrop, m.cfg.CaptureRepair = true, true
				var initial *RepairManifest
				m.cfg.RepairSink = func(manifest RepairManifest) error {
					if initial == nil {
						initial = cloneIncrementalRepairValue(t, &manifest)
					}
					return nil
				}

				preview := m.PreflightPartitions(t.Context())
				require.True(t, preview.Ready, "%+v", preview.Issues)
				require.Len(t, preview.Tables, 1)
				plan := preview.Tables[0].Plan
				require.NotNil(t, plan)
				require.Len(t, plan.Statements, 4)
				require.Equal(t, `DROP TABLE IF EXISTS "Dst"."Root"`, plan.Statements[0].SQL)
				require.Contains(t, plan.Statements[1].SQL, "PARTITION BY RANGE")
				ddl := dialect.JoinSQL(plan.Statements)
				require.NotContains(t, ddl, "CASCADE")
				frozen, err := plan.WithStatements(plan.Statements)
				require.NoError(t, err)
				require.Equal(t, frozen.Fingerprint, plan.Fingerprint)
				require.Empty(t, w.created)

				report := m.Run(t.Context())
				require.False(t, report.HasFailures(), "%+v", report)
				require.Equal(t, []string{ddl}, w.created)
				require.Equal(t, content == "both", len(w.copied) > 0)
				require.NotNil(t, report.PartitionMigration)
				require.Len(t, report.PartitionMigration.Tables, 1)
				require.Equal(t, frozen, report.PartitionMigration.Tables[0].Plan)
				for _, manifest := range []*RepairManifest{initial, report.RepairManifest} {
					require.NotNil(t, manifest)
					require.True(t, manifest.Config.RestrictTableDrop)
					require.Len(t, manifest.Objects, 1)
					obj := manifest.Objects[0]
					require.Equal(t, ddl, obj.DDL)
					require.NotNil(t, obj.PartitionPlan)
					require.Equal(t, frozen.Fingerprint, obj.PartitionPlan.Fingerprint)
					require.Equal(t, frozen.Statements, obj.PartitionPlan.Statements)
					require.Len(t, obj.Units, len(frozen.Statements))
					require.True(t, obj.Units[0].Destructive)
					require.False(t, obj.Units[0].Selected)
					for i, stmt := range frozen.Statements {
						require.Equal(t, stmt.SQL, obj.Units[i].SQL)
						require.Equal(t, stmt.SQL, obj.Units[i].OriginalSQL)
					}
				}
			})
		}
	}
}
