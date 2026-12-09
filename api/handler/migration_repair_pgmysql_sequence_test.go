package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestPGMySQLLegacySequenceRepairsKeepHistoryAndExcludeOnlyUntouchedDuplicates(t *testing.T) {
	db := repairPersistenceDB(t)
	require.NoError(t, db.AutoMigrate(&store.DataMigrationJob{}, &store.DataMigrationReport{}, &store.MigrationRepairAttempt{}))
	job := &store.DataMigrationJob{JobID: "sequence-test", OwnerID: 1, Status: "failed", SrcDBType: "kingbase", DstDBType: "mysql", DstSchema: "app"}
	require.NoError(t, store.CreateDataMigrationJob(job))

	pair := func(table string) (done, pending repair.Object) {
		seq := source.SequenceInfo{TableName: table, ColumnName: "id", StartValue: 42}
		mysql := dialect.NewMySQL()
		ddl := dialect.JoinSQL(mysql.SequenceStatements("app", seq, ""))
		name := dialect.SequenceName(mysql, seq)
		pending = repair.Object{
			ID: name, Kind: "sequence", Table: table, SourceTable: table, Name: name, TargetName: name, Schema: "app",
			DDL: ddl, Status: "pending", OriginalStatus: "pending", RequiresReview: true, Sequence: &seq,
			Units: []repair.Unit{{ID: "step-1", SQL: ddl, OriginalSQL: ddl, Status: "pending", Selected: true}},
		}
		done = pending
		done.ID, done.Name, done.SourceName, done.TargetName = table+"_id_seq", table+"_id_seq", table+"_id_seq", table+"_id_seq"
		done.Status, done.OriginalStatus, done.RequiresReview, done.Sequence = "succeeded", "succeeded", false, nil
		done.Units = []repair.Unit{{ID: "step-1", SQL: ddl, OriginalSQL: ddl, Status: "succeeded"}}
		return done, pending
	}
	done, duplicate := pair("orders")
	another, attempted := pair("customers")
	editedDone, edited := pair("products")
	ambiguousDone, ambiguous := pair("shops")
	secondDone := ambiguousDone
	secondDone.ID, secondDone.SourceName = "second_shops_seq", "second_shops_seq"
	other, unrelated := pair("shops_other")
	other.Schema = "unrelated"
	rows := make([]store.MigrationRepairObject, 0)
	for _, o := range []repair.Object{done, duplicate, another, attempted, editedDone, edited, ambiguousDone, ambiguous, secondDone, other, unrelated} {
		version := 1
		if o.ID == edited.ID {
			version = 2
		}
		rows = append(rows, store.MigrationRepairObject{JobID: job.JobID, ObjectID: o.ID, ObjectJSON: repairJSON(o), Version: version})
	}
	require.NoError(t, store.SeedMigrationRepairs(&store.MigrationRepairBinding{JobID: job.JobID}, rows))
	require.NoError(t, db.Create(&store.MigrationRepairAttempt{ID: "prior-attempt", JobID: job.JobID, ObjectID: attempted.ID, RequestID: "prior", Status: "failed"}).Error)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/jobs/:jobID/repairs", func(c *gin.Context) {
		c.Set("userID", uint(1))
		ListMigrationRepairs(c)
	})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/jobs/"+job.JobID+"/repairs", nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var listed struct {
		Objects []struct {
			Object repair.Object
		}
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &listed))
	ids := make([]string, 0, len(listed.Objects))
	for _, o := range listed.Objects {
		ids = append(ids, o.Object.ID)
	}
	require.NotContains(t, ids, duplicate.ID)
	for _, o := range []repair.Object{done, attempted, edited, ambiguous, unrelated} {
		require.Contains(t, ids, o.ID)
	}
	table := repair.Object{ID: "orders-table", Name: "orders", TargetName: "orders"}
	related, _, err := recoveryRelated(job, table, nil)
	require.NoError(t, err)
	require.Empty(t, related)
	_, _, err = recoveryRelated(job, table, []string{duplicate.ID})
	require.Error(t, err)

	path := "/jobs/" + job.JobID + "/repairs/" + duplicate.ID
	read := repairRequest(t, http.MethodGet, path, "", 1, GetMigrationRepair)
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	execute := repairRequest(t, http.MethodPost, path, `{"version":1,"confirmed":true,"request_id":"duplicate"}`, 1, ExecuteMigrationRepair)
	require.Equal(t, http.StatusBadRequest, execute.Code, execute.Body.String())
	require.Contains(t, execute.Body.String(), "此序列的自增调整已有成功记录")
	record, err := store.GetMigrationRepairObject(job.JobID, duplicate.ID)
	require.NoError(t, err)
	require.JSONEq(t, repairJSON(duplicate), record.ObjectJSON)
	require.Equal(t, 1, record.Version)
}
