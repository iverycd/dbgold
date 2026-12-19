package datamigrate

import (
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestSQLServerGaussDBIndexesReusePreparedDefinitions(t *testing.T) {
	testGaussDBIndexesReusePreparedDefinitions(t, "sqlserver")
}

func TestSQLServerGaussDBIndexesPartitionScopeAndPreflightLifetime(t *testing.T) {
	testGaussDBIndexesPartitionScopeAndPreflightLifetime(t, "sqlserver")
}

func TestSQLServerGaussDBIndexesKeepKnownPartitionDependency(t *testing.T) {
	testGaussDBIndexesKeepKnownPartitionDependency(t, "sqlserver")
}

func TestSQLServerGaussDBIndexesScope(t *testing.T) {
	testGaussDBIndexesScope(t, "sqlserver")
}

func TestSQLServerGaussDBIndexesRetryFailedRead(t *testing.T) {
	testGaussDBIndexesRetryFailedRead(t, "sqlserver")
}

func TestSQLServerGaussDBIndexesRefreshBetweenRuns(t *testing.T) {
	testGaussDBIndexesRefreshBetweenRuns(t, "sqlserver")
}

func TestSQLServerGaussDBIndexesReportFailedTableDependency(t *testing.T) {
	testGaussDBIndexesReportFailedTableDependency(t, "sqlserver")
}

func TestSQLServerGaussDBIndexesKeepCatalogOrderAndTableIdentity(t *testing.T) {
	m, r, w := newGaussDBIndexRun(t, "sqlserver")
	m.cfg.LowerCaseNames = false

	// SQL Server can list "accounts" before "Orders" under its collation.
	// The partitioned table is read first, but post-DDL must follow ListTables.
	r.tables[0] = "accounts"
	r.ddl["accounts"] = &source.TableDDLInfo{TableName: "accounts", Columns: r.ddl["Accounts"].Columns}
	r.specs["Orders"] = partitionFlowSpec()
	r.specs["Orders"].Method = "RANGE"
	r.indexes[0].TableName = "accounts"
	r.indexes[0].IndexName, r.indexes[1].IndexName = "IX_Shared", "IX_Shared"

	report := m.Run(t.Context())
	require.False(t, report.HasFailures(), "tables=%+v indexes=%+v", report.Tables, report.Indexes)
	require.Equal(t, [][]string{{"Orders"}, {"accounts"}}, r.queries)
	require.Equal(t, r.indexes, w.indexes)
	require.Equal(t, 2, report.Indexes.Success)
	require.NotNil(t, report.RepairManifest)
	var owners []string
	for _, obj := range report.RepairManifest.Objects {
		if obj.Kind == "index" {
			require.Equal(t, "IX_Shared", obj.SourceName)
			require.Equal(t, "succeeded", obj.Status)
			owners = append(owners, obj.SourceTable)
		}
	}
	require.Equal(t, []string{"accounts", "Orders"}, owners)
}

func TestSQLServerGaussDBIndexesKeepLegacyPathForOtherTargets(t *testing.T) {
	m, r, _ := newGaussDBIndexRun(t, "sqlserver")
	m.writer = &mockWriter{}
	m.cfg.TargetDBType = "postgres"

	report := m.Run(t.Context())
	require.False(t, report.HasFailures())
	require.Empty(t, r.queries)
	require.Equal(t, 2, r.unscoped)
	require.Equal(t, 2, report.Indexes.Success)
}
