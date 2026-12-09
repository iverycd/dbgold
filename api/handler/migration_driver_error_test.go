package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/repair"
	"dbgold/store"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

func TestRepairDriverDiagnosticsPersistByAttempt(t *testing.T) {
	seedHandlerRepair(t)
	row, err := store.GetMigrationRepairObject("job", "table")
	require.NoError(t, err)
	var object repair.Object
	require.NoError(t, json.Unmarshal([]byte(row.ObjectJSON), &object))
	object.OriginalDriverError = &failure.DriverError{Message: "first migration failure", Code: "1050"}
	object.Units[0].DriverError = object.OriginalDriverError
	require.NoError(t, store.SaveMigrationRepairObject("job", object.ID, row.Version, repairJSON(object)))

	first := &store.MigrationRepairAttempt{ID: "first", JobID: "job", RequestID: "one", OwnerID: 1, ObjectID: "table", Scope: "write-target", Kind: "ddl", Status: "running"}
	_, claimed, err := store.ClaimRepairAttempt(first, row.Version+1, 1)
	require.NoError(t, err)
	require.True(t, claimed)
	server := &mysql.MySQLError{Number: 1050, SQLState: [5]byte{'4', '2', 'S', '0', '1'}, Message: "table exists\nsecond driver line"}
	writeErr := failure.TargetDriver(server)
	var executed []repair.Unit
	observer := repair.WithObserver(t.Context(), recoveryAttemptObserver(first, &executed))
	require.NoError(t, repair.Observe(observer, object.Units[0].SQL, "running", nil))
	require.NoError(t, repair.Observe(observer, object.Units[0].SQL, "failed", writeErr))
	finishRepair(first, object, fmt.Errorf("建表失败: %w", writeErr))

	second := &store.MigrationRepairAttempt{ID: "second", JobID: "job", RequestID: "retry", OwnerID: 1, ObjectID: "table", Scope: "write-target", Kind: "ddl", Status: "running"}
	_, claimed, err = store.ClaimRepairAttempt(second, row.Version+2, 1)
	require.NoError(t, err)
	require.True(t, claimed)
	retry := repair.AttemptUnits(executed)
	retry[0].Status, retry[0].Error = "succeeded", ""
	second.UnitsJSON = repairJSON(retry)
	finishRepair(second, object, nil)
	row, err = store.GetMigrationRepairObject("job", object.ID)
	require.NoError(t, err)
	require.Contains(t, row.ObjectJSON, "first migration failure")

	response := repairRequest(t, http.MethodGet, "/jobs/job/repairs/table", "", 1, ListMigrationRepairAttempts)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var payload struct {
		Attempts []struct {
			ID          string               `json:"id"`
			DriverError *failure.DriverError `json:"driver_error"`
			Units       []repair.Unit        `json:"units"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload))
	require.Len(t, payload.Attempts, 2)
	for _, attempt := range payload.Attempts {
		require.Len(t, attempt.Units, 1)
		if attempt.ID == first.ID {
			want := &failure.DriverError{Message: server.Message, Code: "1050", SQLState: "42S01"}
			require.Equal(t, want, attempt.DriverError)
			require.Equal(t, want, attempt.Units[0].DriverError)
		} else {
			require.Equal(t, second.ID, attempt.ID)
			require.Nil(t, attempt.DriverError)
			require.Nil(t, attempt.Units[0].DriverError)
		}
	}
}
