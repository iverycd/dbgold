package datamigrate

import (
	"testing"

	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestMySQLXuguInlineIdentityKeysRepairManifest(t *testing.T) {
	r, w, m := newXuguPartitionPreflightFixture()
	r.views = nil
	id := &r.ddl["A"].Columns[0]
	id.Extra = "auto_increment"
	id.XuguIdentityNext = "901"
	id.XuguIdentityPrimaryKey = true
	m.cfg.CaptureRepair = true

	report := m.Run(t.Context())
	require.Equal(t, 3, report.Tables.Success)
	require.Zero(t, report.Tables.Failed)
	require.Equal(t, 3, report.PrimaryKeys.Total)
	require.Equal(t, 3, report.PrimaryKeys.Success)
	require.Equal(t, 3, report.Indexes.Total)
	require.Equal(t, 3, report.Indexes.Success)
	for _, index := range w.indexes {
		require.NotEqual(t, "a", index.TableName, "an inline identity key was sent to the standalone writer")
	}
	require.NotNil(t, report.RepairManifest)
	var tableSeen, deferredPKSeen bool
	for _, object := range report.RepairManifest.Objects {
		if object.Kind == "table" && object.SourceTable == "A" {
			tableSeen = true
			require.Equal(t, "succeeded", object.Status)
			require.Contains(t, object.DDL, "IDENTITY(901,1)")
			require.Contains(t, object.DDL, `PRIMARY KEY ("id")`)
		}
		if object.Kind == "primary_key" || object.Kind == "index" {
			require.NotEqual(t, "A", object.SourceTable, "an inline identity key should have no separate ledger entry")
		}
		if object.Kind == "primary_key" && object.SourceTable == "Z" {
			deferredPKSeen = true
			require.Equal(t, "succeeded", object.Status)
			require.Contains(t, object.DDL, "ALTER TABLE")
		}
	}
	require.True(t, tableSeen)
	require.True(t, deferredPKSeen)
}

func TestMySQLXuguRepairTypePreviewKeepsDuplicateIdentityPlain(t *testing.T) {
	for _, tc := range []struct {
		name       string
		savedPlain bool
	}{
		{name: "historical report probes duplicates"},
		{name: "saved plain column survives source cleanup", savedPlain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, w, m := newXuguPartitionPreflightFixture()
			m.cfg.Content, m.cfg.TargetSchema = "schema_only", "dst"
			id := source.ColumnInfo{Name: "Id", DataType: "int", Extra: "auto_increment", XuguIdentityNext: "11"}
			r.ddl["A"].Columns[0] = id
			obj := repair.Object{Kind: "table", Schema: "dst", SourceTable: "A", TargetName: "a", ColumnMapping: map[string]string{"Id": "id"}}
			if tc.savedPlain {
				obj.SourceColumns = []source.ColumnInfo{id}
				obj.Columns = []source.ColumnInfo{{Name: "id", DataType: "INT"}}
			}
			probes := 0
			r.duplicateIdentities = func(info *source.TableDDLInfo) ([]string, error) {
				probes++
				require.False(t, tc.savedPlain, "the recorded target column mapping should be reused")
				require.Equal(t, "A", info.TableName)
				return []string{"Id"}, nil
			}
			plan, _, err := PreviewRepairTableTypes(t.Context(), r, w, m.cfg, obj, nil, map[string]string{"Id": "BIGINT"})
			require.NoError(t, err)
			require.Len(t, plan.Units, 1)
			require.Contains(t, plan.Units[0].SQL, `"id" BIGINT NOT NULL`)
			require.NotContains(t, plan.Units[0].SQL, "IDENTITY")
			require.Equal(t, []source.ColumnInfo{id}, plan.SourceColumns)
			if !tc.savedPlain {
				require.Equal(t, 1, probes)
			}
		})
	}
}
