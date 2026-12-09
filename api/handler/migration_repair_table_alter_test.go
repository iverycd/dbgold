package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/store"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestTableAlterRepairWorkflow(t *testing.T) {
	f := seedTableTypeHandler(t, "failed")
	require.NoError(t, store.DB.AutoMigrate(&store.MigrationRepairLock{}))
	f.original.Units = []repair.Unit{{ID: "initial", SQL: "CREATE TABLE orders (amount integer)", Status: "failed"}}
	require.NoError(t, store.DB.Model(&store.MigrationRepairObject{}).Where("job_id = ?", "type-repair").Update("object_json", repairJSON(f.original)).Error)

	open, inspect, plan, execute := newTableAlterWriter, inspectTableAlterTarget, planTableAlter, executeTableAlter
	t.Cleanup(func() {
		newTableAlterWriter, inspectTableAlterTarget, planTableAlter, executeTableAlter = open, inspect, plan, execute
	})
	newTableAlterWriter = func(_ context.Context, _ *store.Connection, _ string, _ target.ConnPoolConfig, _ ...string) (target.Writer, error) {
		return &tableTypeTestWriter{}, nil
	}
	exists, definition, current := true, "structure-v1", "integer"
	inspectTableAlterTarget = func(context.Context, target.Writer, repair.Object) (repair.TableAlterTarget, error) {
		return repair.TableAlterTarget{Exists: exists, Columns: []repair.TableTypeColumn{{TargetName: "amount", TargetType: current}}}, nil
	}
	planTableAlter = func(_ context.Context, _ target.Writer, obj repair.Object, types map[string]string) (*repair.TableAlterPlan, []repair.Unit, error) {
		sql := fmt.Sprintf(`ALTER TABLE %q.%q ALTER COLUMN "amount" TYPE %s`, obj.Schema, obj.TargetName, types["amount"])
		return &repair.TableAlterPlan{ColumnTypes: types, TargetFingerprint: definition}, []repair.Unit{{ID: "alter", SQL: sql, OriginalSQL: sql, Status: "pending", Selected: true}}, nil
	}
	outcome := "succeeded"
	const driverMessage = "numeric field overflow\nValue exceeds the requested precision"
	executeTableAlter = func(_ context.Context, _ target.Writer, obj repair.Object, units []repair.Unit, onStep func([]repair.Unit) error) ([]repair.Unit, error) {
		if obj.TableAlterPlan.TargetFingerprint != definition {
			return units, fmt.Errorf("目标表定义发生变化，请重新生成并核对 ALTER SQL")
		}
		units[0].Status = "running"
		if err := onStep(units); err != nil {
			return units, err
		}
		units[0].Status = outcome
		switch outcome {
		case "failed":
			err := failure.TargetDriver(&pq.Error{Code: "22003", Message: driverMessage})
			units[0].DriverError = failure.DriverDiagnostic(err)
			return units, err
		case "unknown":
			return units, context.DeadlineExceeded
		}
		return units, nil
	}
	getObj := func() (int, repair.Object) {
		t.Helper()
		row, err := store.GetMigrationRepairObject("type-repair", "orders")
		require.NoError(t, err)
		var obj repair.Object
		require.NoError(t, json.Unmarshal([]byte(row.ObjectJSON), &obj))
		return row.Version, obj
	}
	save := func(req tableTypeRepairRequest, status int) {
		t.Helper()
		body := struct {
			tableTypeRepairRequest
			Mode string `json:"mode"`
		}{req, "table_types"}
		r := repairRequest(t, http.MethodPut, tableTypeRepairPath, repairJSON(body), 1, SaveMigrationRepairDraft)
		require.Equal(t, status, r.Code, r.Body.String())
	}
	run := func(req executeMigrationRepairRequest, status int) *store.MigrationRepairAttempt {
		t.Helper()
		r := repairRequest(t, http.MethodPost, tableTypeRepairPath, repairJSON(req), 1, ExecuteMigrationRepair)
		require.Equal(t, status, r.Code, r.Body.String())
		if status != http.StatusAccepted {
			return nil
		}
		var attempt store.MigrationRepairAttempt
		require.Eventually(t, func() bool {
			return store.DB.First(&attempt, "job_id = ? AND request_id = ?", "type-repair", req.RequestID).Error == nil && attempt.Status != "running"
		}, 5*time.Second, 10*time.Millisecond)
		return &attempt
	}

	exists = false
	baseline := readTableTypeHandlerPreview(t, tableTypeRepairRequest{Version: 1})
	require.Equal(t, "create", baseline.Operation)
	require.Equal(t, "Amount", baseline.Columns[0].SourceName)
	exists = true
	baseline = readTableTypeHandlerPreview(t, tableTypeRepairRequest{Version: 1})
	require.Equal(t, "alter", baseline.Operation)
	require.Equal(t, "integer", baseline.Columns[0].TargetType)
	require.Empty(t, baseline.Fingerprint)
	require.Equal(t, 1, f.opened, "existing target needs no source connection")
	req := tableTypeRepairRequest{Version: 1, Operation: "alter", ColumnTypes: map[string]string{"amount": "DECIMAL(20,6)"}}
	preview := readTableTypeHandlerPreview(t, req)
	require.Contains(t, preview.Units[0].SQL, `ALTER TABLE "app"."orders"`)
	req.PlanFingerprint = preview.Fingerprint
	definition = "structure-v2"
	save(req, http.StatusConflict)
	req.PlanFingerprint = readTableTypeHandlerPreview(t, req).Fingerprint
	save(req, http.StatusOK)
	version, obj := getObj()
	require.Equal(t, 2, version)
	require.Equal(t, "draft", obj.TableAlterPlan.Status)
	require.Equal(t, version, obj.TableAlterPlan.ObjectVersion)
	require.Empty(t, obj.AppliedTargetColumnTypes)
	exec := executeMigrationRepairRequest{Version: 2, Operation: "alter", RequestID: "initial-alter"}
	run(exec, http.StatusBadRequest)
	exec.Confirmed = true
	require.NoError(t, store.SaveMigrationRepairObject("type-repair", "orders", version, repairJSON(obj)))
	exec.Version = version + 1
	run(exec, http.StatusConflict)
	req.Version = exec.Version
	req.PlanFingerprint = readTableTypeHandlerPreview(t, req).Fingerprint
	save(req, http.StatusOK)
	exec.Version++
	definition = "structure-v3"
	stale := run(exec, http.StatusAccepted)
	require.Equal(t, "failed", stale.Status)
	require.Contains(t, stale.Error, "目标表定义发生变化")
	version, obj = getObj()
	require.Empty(t, obj.AppliedTargetColumnTypes)

	req.Version = version
	req.PlanFingerprint = readTableTypeHandlerPreview(t, req).Fingerprint
	save(req, http.StatusOK)
	exec.Version, exec.RequestID = version+1, "good-alter"
	confirmed := run(exec, http.StatusAccepted)
	require.Equal(t, repair.TableAlterAttemptKind, confirmed.Kind)
	require.Equal(t, "succeeded", confirmed.Status)
	require.Equal(t, confirmed.ID, run(exec, http.StatusAccepted).ID)
	version, obj = getObj()
	require.Equal(t, f.original.Status, obj.Status)
	require.Equal(t, f.original.DataStatus, obj.DataStatus)
	require.Equal(t, f.original.OriginalError, obj.OriginalError)
	require.Equal(t, f.original.Units, obj.Units)
	require.Equal(t, req.ColumnTypes, obj.AppliedTargetColumnTypes)
	current = "decimal(20,6)"

	req.Version, req.ColumnTypes = version, map[string]string{"amount": "DECIMAL(7,2)"}
	req.PlanFingerprint = readTableTypeHandlerPreview(t, req).Fingerprint
	save(req, http.StatusOK)
	exec.Version, exec.RequestID, outcome = version+1, "driver-rejected-alter", "failed"
	failed := run(exec, http.StatusAccepted)
	require.Equal(t, "failed", failed.Status)
	var diagnostic failure.DriverError
	require.NoError(t, json.Unmarshal([]byte(failed.DriverErrorJSON), &diagnostic))
	require.Equal(t, driverMessage, diagnostic.Message)
	require.Equal(t, "22003", diagnostic.SQLState)
	version, obj = getObj()
	require.Equal(t, "DECIMAL(20,6)", obj.AppliedTargetColumnTypes["amount"])

	req.Version = version
	req.PlanFingerprint = readTableTypeHandlerPreview(t, req).Fingerprint
	save(req, http.StatusOK)
	exec.Version, exec.RequestID, outcome = version+1, "uncertain-alter", "unknown"
	require.Equal(t, "unknown", run(exec, http.StatusAccepted).Status)
	version, obj = getObj()
	require.Equal(t, "unknown", obj.TableAlterPlan.Status)
	require.Equal(t, "DECIMAL(20,6)", obj.AppliedTargetColumnTypes["amount"])
	baseline = readTableTypeHandlerPreview(t, tableTypeRepairRequest{Version: version})
	require.Equal(t, current, baseline.Columns[0].TargetType)
	require.Contains(t, baseline.Blocker, "执行结果未知")
	exec.Version, exec.RequestID = version, "blocked-replay"
	run(exec, http.StatusBadRequest)
}

func TestTableTypeInventoryReportsWhichStageTimedOut(t *testing.T) {
	f := seedTableTypeHandler(t, "failed")
	open, inspect := newTableAlterWriter, inspectTableAlterTarget
	t.Cleanup(func() { newTableAlterWriter, inspectTableAlterTarget = open, inspect })
	var budget context.Context
	failOpen := true
	newTableAlterWriter = func(ctx context.Context, _ *store.Connection, _ string, _ target.ConnPoolConfig, _ ...string) (target.Writer, error) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.Positive(t, time.Until(deadline))
		require.LessOrEqual(t, time.Until(deadline), tableTypeInventoryTimeout)
		budget = ctx
		if failOpen {
			return nil, context.DeadlineExceeded
		}
		return &tableTypeTestWriter{}, nil
	}
	inspectTableAlterTarget = func(ctx context.Context, _ target.Writer, _ repair.Object) (repair.TableAlterTarget, error) {
		require.Equal(t, budget, ctx)
		return repair.TableAlterTarget{}, context.DeadlineExceeded
	}
	response := repairRequest(t, http.MethodPost, tableTypeRepairPath, `{"version":1}`, 1, PreviewMigrationRepairTableTypes)
	require.Equal(t, http.StatusGatewayTimeout, response.Code, response.Body.String())
	require.JSONEq(t, `{"error":"连接目标库超时，请重试。"}`, response.Body.String())

	failOpen = false
	response = repairRequest(t, http.MethodPost, tableTypeRepairPath, `{"version":1}`, 1, PreviewMigrationRepairTableTypes)
	require.Equal(t, http.StatusGatewayTimeout, response.Code, response.Body.String())
	require.JSONEq(t, `{"error":"读取目标表列定义超时，请重试。"}`, response.Body.String())
	require.Zero(t, f.opened, "a timeout is not evidence that the target table is missing")

	inspectTableAlterTarget = func(ctx context.Context, _ target.Writer, _ repair.Object) (repair.TableAlterTarget, error) {
		require.Equal(t, budget, ctx)
		return repair.TableAlterTarget{}, nil
	}
	previousSource := openTableTypeRepair
	t.Cleanup(func() { openTableTypeRepair = previousSource })
	openTableTypeRepair = func(ctx context.Context, src, dst *store.Connection, binding *store.MigrationRepairBinding) (source.Reader, target.Writer, error) {
		require.Equal(t, budget, ctx, "a confirmed missing table uses the remaining inventory budget")
		return previousSource(ctx, src, dst, binding)
	}
	preview := readTableTypeHandlerPreview(t, tableTypeRepairRequest{Version: 1})
	require.Equal(t, "create", preview.Operation)
	require.Equal(t, 1, f.opened)
}
