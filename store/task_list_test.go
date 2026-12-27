package store

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryDataMigrationJobsWithConnFiltersAndPaginates(t *testing.T) {
	setupTestDB(t)
	src := &Connection{OwnerID: 1, Name: "legacy-source", DBType: "mysql", Host: "10.0.0.10", Port: 3306, Database: "orders", Username: "reader", Password: "secret"}
	dst := &Connection{OwnerID: 1, Name: "legacy-target", DBType: "postgres", Host: "10.0.0.20", Port: 5432, Database: "warehouse", Username: "writer", Password: "secret"}
	require.NoError(t, CreateConnection(src))
	require.NoError(t, CreateConnection(dst))

	for i := 0; i < 22; i++ {
		job := &DataMigrationJob{
			OwnerID: 1, JobID: fmt.Sprintf("owned-%02d", i), SrcConnID: src.ID, DstConnID: dst.ID,
			SrcDBType: "mysql", DstDBType: "postgres", Status: "done", DstSchema: "analytics",
		}
		if i == 0 {
			job.BatchID = "batch-special"
			job.Status = "failed"
			job.SrcConnName = "frozen-source"
			job.SrcConnHost = "192.0.2.10"
			job.SrcConnDatabase = "frozen_orders"
			job.DstConnName = "frozen-target"
			job.DstConnHost = "192.0.2.20"
			job.DstConnDatabase = "frozen_warehouse"
		}
		require.NoError(t, CreateDataMigrationJob(job))
	}
	require.NoError(t, CreateDataMigrationJob(&DataMigrationJob{OwnerID: 2, JobID: "other-owner", Status: "done"}))

	page, err := QueryDataMigrationJobsWithConn(1, false, JobListFilter{Page: 1, PageSize: 20, Origin: "all"})
	require.NoError(t, err)
	assert.EqualValues(t, 22, page.Total)
	assert.Len(t, page.Items, 20)
	assert.Equal(t, "owned-21", page.Items[0].JobID)

	batch, err := QueryDataMigrationJobsWithConn(1, false, JobListFilter{Page: 1, PageSize: 20, Origin: "batch", Status: "failed", Keyword: "192.0.2.10"})
	require.NoError(t, err)
	require.Len(t, batch.Items, 1)
	assert.Equal(t, "batch-special", batch.Items[0].BatchID)
	assert.Equal(t, "frozen-source", batch.Items[0].SrcConn.Name)

	legacy, err := QueryDataMigrationJobsWithConn(1, false, JobListFilter{Page: 1, PageSize: 20, Origin: "single", Keyword: "legacy-source"})
	require.NoError(t, err)
	assert.EqualValues(t, 21, legacy.Total)
	assert.NotEmpty(t, legacy.Items)
	assert.Equal(t, "legacy-source", legacy.Items[0].SrcConn.Name)
}

func TestDataMigrationOutcomeUpgradePreservesHistoricalStatus(t *testing.T) {
	setupTestDB(t)
	require.NoError(t, DB.Exec("ALTER TABLE data_migration_jobs DROP COLUMN outcome").Error)
	require.NoError(t, DB.Exec(`INSERT INTO data_migration_jobs (job_id, status, owner_id) VALUES ('ok', 'done', 1), ('old', 'failed', 1)`).Error)
	require.NoError(t, DB.AutoMigrate(&DataMigrationJob{}))
	for _, status := range []string{"done", "failed"} {
		page, err := QueryDataMigrationJobsWithConn(1, false, JobListFilter{Page: 1, PageSize: 20, Status: status})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, status, page.Items[0].Status)
		require.Empty(t, page.Items[0].Outcome)
	}
}

func TestDataMigrationScopeUpgradeKeepsLegacySnapshots(t *testing.T) {
	setupTestDB(t)
	require.NoError(t, DB.Exec("ALTER TABLE data_migration_jobs DROP COLUMN saved_source_fingerprint").Error)
	require.NoError(t, DB.Exec("ALTER TABLE data_migration_jobs DROP COLUMN saved_target_fingerprint").Error)
	require.NoError(t, DB.Exec(`INSERT INTO data_migration_jobs
		(job_id, src_conn_name, src_conn_database, source_connection_database, source_schema, dst_conn_database)
		VALUES ('old-scope', 'source', 'orders', 'defaultdb', '', 'archive')`).Error)
	require.NoError(t, DB.AutoMigrate(&DataMigrationJob{}))
	old, err := GetDataMigrationJobWithConn("old-scope")
	require.NoError(t, err)
	require.Empty(t, old.SavedSourceFingerprint)
	require.Empty(t, old.SavedTargetFingerprint)
	require.Equal(t, "orders", old.SrcConn.Database)
	require.Equal(t, "defaultdb", old.SourceConnectionDatabase)
	require.Empty(t, old.SourceSchema)
	require.Equal(t, "archive", old.DstConn.Database)
}

func TestScopedMigrationHistoryUsesActualCatalogsWithoutConnectionNames(t *testing.T) {
	setupTestDB(t)
	conn := &Connection{OwnerID: 1, DBType: "postgres", Name: "saved", Database: "defaultdb"}
	require.NoError(t, CreateConnection(conn))
	require.NoError(t, CreateDataMigrationJob(&DataMigrationJob{
		JobID: "scoped", OwnerID: 1, SrcConnID: conn.ID, DstConnID: conn.ID,
		SavedSourceFingerprint: "saved", SavedTargetFingerprint: "saved",
		SrcConnDatabase: "orders", SourceSchema: "Sales", DstConnDatabase: "archive",
	}))
	job, err := GetDataMigrationJobWithConn("scoped")
	require.NoError(t, err)
	require.Equal(t, "orders", job.SrcConn.Database)
	require.Equal(t, "archive", job.DstConn.Database)
	page, err := QueryDataMigrationJobsWithConn(1, false, JobListFilter{Page: 1, PageSize: 10, Keyword: "sales"})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, job.SrcConn, page.Items[0].SrcConn)
	require.Equal(t, job.DstConn, page.Items[0].DstConn)
}

func TestEstimatedTransferUpgradeKeepsHistoricalTotalsUnknown(t *testing.T) {
	setupTestDB(t)
	require.NoError(t, DB.Exec("ALTER TABLE data_migration_jobs DROP COLUMN estimated_transfer_bytes").Error)
	require.NoError(t, DB.Exec(`INSERT INTO data_migration_jobs (job_id, status) VALUES ('old-transfer', 'done')`).Error)
	require.NoError(t, DB.AutoMigrate(&DataMigrationJob{}))
	job, err := GetDataMigrationJobWithConn("old-transfer")
	require.NoError(t, err)
	require.Nil(t, job.EstimatedTransferBytes)
}

func TestOracleReadStrategyUpgradePreservesLegacyPagination(t *testing.T) {
	setupTestDB(t)
	require.NoError(t, DB.Exec("ALTER TABLE data_migration_jobs DROP COLUMN oracle_read_strategy").Error)
	require.NoError(t, DB.Exec(`INSERT INTO data_migration_jobs (job_id, src_db_type, dst_db_type, status) VALUES ('old-oracle', 'oracle', 'gaussdb', 'done')`).Error)
	require.NoError(t, DB.AutoMigrate(&DataMigrationJob{}))
	job, err := GetDataMigrationJobWithConn("old-oracle")
	require.NoError(t, err)
	require.Empty(t, job.OracleReadStrategy)
	require.Equal(t, "done", job.Status)
}

func TestQueryIncrementalJobsWithConnStatusGroupsAndSearch(t *testing.T) {
	setupTestDB(t)
	src := &Connection{OwnerID: 1, Name: "cdc-source", DBType: "mysql", Host: "10.1.0.10", Port: 3306, Database: "source_db", Username: "reader", Password: "secret"}
	dst := &Connection{OwnerID: 1, Name: "cdc-target", DBType: "postgres", Host: "10.1.0.20", Port: 5432, Database: "target_db", Username: "writer", Password: "secret"}
	require.NoError(t, CreateConnection(src))
	require.NoError(t, CreateConnection(dst))

	statuses := []string{"running", "snapshot", "paused_ddl", "ready_with_warnings", "failed", "stopped", "aborted"}
	for i, status := range statuses {
		require.NoError(t, CreateIncrementalJob(&IncrementalMigrationJob{
			OwnerID: 1, JobID: fmt.Sprintf("cdc-%d", i), SrcConnID: src.ID, DstConnID: dst.ID,
			SrcDatabase: "selected_source", TargetSchema: "app_schema", Status: status, LocatorStrategyVersion: 1,
		}))
	}
	require.NoError(t, CreateIncrementalJob(&IncrementalMigrationJob{OwnerID: 2, JobID: "cdc-other", Status: "running"}))

	active, err := QueryIncrementalJobsWithConn(1, false, JobListFilter{Page: 1, PageSize: 20, Status: "active", Keyword: "cdc-source"})
	require.NoError(t, err)
	assert.EqualValues(t, 2, active.Total)

	attention, err := QueryIncrementalJobsWithConn(1, false, JobListFilter{Page: 1, PageSize: 20, Status: "attention", Keyword: "app_schema"})
	require.NoError(t, err)
	assert.EqualValues(t, 3, attention.Total)

	completed, err := QueryIncrementalJobsWithConn(1, false, JobListFilter{Page: 1, PageSize: 20, Status: "completed"})
	require.NoError(t, err)
	require.Len(t, completed.Items, 1)
	assert.Equal(t, "stopped", completed.Items[0].Status)
}

func TestCharLengthUpgradePreservesLegacyOptions(t *testing.T) {
	setupTestDB(t)
	require.NoError(t, DB.Exec("ALTER TABLE data_migration_jobs DROP COLUMN char_length_multiplier").Error)
	require.NoError(t, DB.Exec("ALTER TABLE data_migration_jobs DROP COLUMN scale_fixed_char").Error)
	require.NoError(t, DB.Exec(`INSERT INTO data_migration_jobs (job_id, src_db_type, dst_db_type, char_in_length, use_nvarchar2) VALUES ('old-size', 'oracle', 'gaussdb', 1, 1)`).Error)
	require.NoError(t, DB.AutoMigrate(&DataMigrationJob{}))
	job, err := GetDataMigrationJobWithConn("old-size")
	require.NoError(t, err)
	require.Equal(t, 1.0, job.CharLengthMultiplier)
	require.False(t, job.ScaleFixedChar)
	require.True(t, job.CharInLength)
	require.True(t, job.UseNvarchar2)
}
