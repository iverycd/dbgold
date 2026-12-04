package datamigrate

import (
	"testing"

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
