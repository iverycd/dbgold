package target

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func oracleGaussRepairObject(t *testing.T, owner bool) (*GaussDBWriter, sqlmock.Sqlmock, repair.Object) {
	t.Helper()
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	w := pgSequenceWriter(db, "App", "gaussdb").(*GaussDBWriter)
	seq := source.SequenceInfo{TableName: "Orders", ColumnName: "ID", StartValue: 12,
		OracleGauss: &source.OracleGaussSequence{Name: "S", ChangeOwner: owner}}
	obj := repair.Object{Kind: "sequence", Schema: w.schema, Table: seq.TableName, Sequence: &seq, TargetName: dialect.SequenceName(w.dia, seq)}
	// The saved plan reflects older data, not the original source position.
	planned := seq
	planned.StartValue = 501
	for i, s := range w.dia.SequenceStatements(w.schema, planned, oracleGaussRepairOwner(obj)) {
		obj.Units = append(obj.Units, repair.Unit{ID: fmt.Sprintf("step-%d", i+1), SQL: s.SQL, OriginalSQL: s.SQL, Status: "pending", Selected: true})
	}
	return w, m, obj
}

func TestOracleGaussSequenceRepairScope(t *testing.T) {
	ctx := context.Background()
	w, m, obj := oracleGaussRepairObject(t, true)
	require.NoError(t, ValidateOracleGaussSequenceRepair(obj, obj.Units, "gaussdb"))
	require.Error(t, ValidateOracleGaussSequenceRepair(obj, obj.Units, "postgres"))
	require.Error(t, ValidateOracleGaussSequenceRepair(obj, obj.Units[1:], "gaussdb"))
	for _, mutate := range []func(*repair.Object){
		func(o *repair.Object) { o.Table = "Other" },
		func(o *repair.Object) { o.TargetName = "seq_Other_ID" },
		func(o *repair.Object) { o.Units[0].SQL += "0" },
		func(o *repair.Object) { o.Units = slices.Delete(o.Units, 1, 2) },
		func(o *repair.Object) { o.Units[1], o.Units[2] = o.Units[2], o.Units[1] },
		func(o *repair.Object) { o.Units[1].Selected = false },
		func(o *repair.Object) { o.Units[0].Status = "unknown" },
		func(o *repair.Object) {
			q := oracleGaussSetval(o.Schema, "other", 100)
			o.Units = append(o.Units, repair.Unit{ID: "extra", SQL: q, OriginalSQL: q, Selected: true})
		},
	} {
		bad := obj
		bad.Units = slices.Clone(obj.Units)
		mutate(&bad)
		_, err := ExecuteRepair(ctx, w, bad, bad.Units, nil)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "was not expected")
	}
	require.NoError(t, m.ExpectationsWereMet())
}

func oracleGaussPendingAdvance(obj *repair.Object, next int64) {
	obj.Units = slices.Clone(obj.Units[1:])
	for i := range obj.Units {
		obj.Units[i].ID = fmt.Sprintf("step-%d", i+1)
		obj.Units[i].Status, obj.Units[i].Selected = "succeeded", false
	}
	q := oracleGaussSetval(obj.Schema, obj.TargetName, next)
	obj.Units = append(obj.Units, repair.Unit{ID: "advance", SQL: q, OriginalSQL: q, Status: "failed", Selected: true})
}

func expectGaussRepairColumn(m sqlmock.Sqlmock, bound bool) {
	rows := sqlmock.NewRows([]string{"type", "kind", "owned", "default", "expected", "reusable"})
	if bound {
		rows.AddRow("bigint", "S", true, "nextval('s'::regclass)", "nextval('s'::regclass)", true)
	} else {
		rows.AddRow("bigint", nil, nil, nil, nil, true)
	}
	m.ExpectQuery("SELECT pg_catalog.format_type").WithArgs("App", "Orders", "ID", "seq_Orders_ID", `"App"."Orders"`).WillReturnRows(rows)
}

func expectGaussRepairState(m sqlmock.Sqlmock, next int64) {
	m.ExpectQuery(`SELECT last_value,is_called,increment_by,min_value,max_value,is_cycled FROM "App"."seq_Orders_ID"`).
		WillReturnRows(sqlmock.NewRows([]string{"last", "called", "step", "min", "max", "cycle"}).AddRow(next, false, 1, 1, 20000, false))
}

func expectGaussRepairPlan(m sqlmock.Sqlmock, next int64) {
	expectGaussRepairColumn(m, next != 0)
	m.ExpectQuery(`SELECT MAX\("ID"\) FROM "App"."Orders"`).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(999))
	if next != 0 {
		expectGaussRepairState(m, next)
	}
}

func TestOracleGaussSequenceRepairRecomputesSavedStart(t *testing.T) {
	w, m, obj := oracleGaussRepairObject(t, true)
	expectGaussRepairPlan(m, 0)
	for i, unit := range obj.Units {
		q := unit.SQL
		if i == 0 {
			q = strings.Replace(q, "START 501", "START 1000", 1)
		}
		m.ExpectExec(regexp.QuoteMeta(q)).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	expectGaussRepairColumn(m, true)
	var ledger [][]repair.Unit
	out, err := ExecuteRepair(context.Background(), w, obj, obj.Units, func(u []repair.Unit) error {
		ledger = append(ledger, u)
		return nil
	})
	require.NoError(t, err)
	require.Contains(t, obj.Units[0].SQL, "START 501")
	require.Len(t, ledger, len(out)*2)
	require.Contains(t, ledger[0][0].SQL, "START 1000")
	require.Equal(t, "running", ledger[0][0].Status)
	require.Equal(t, out, ledger[len(ledger)-1])
	require.Equal(t, out[0].SQL, out[0].OriginalSQL)
	for _, u := range out {
		require.Equal(t, "succeeded", u.Status)
		require.False(t, u.Selected)
	}
	require.NoError(t, m.ExpectationsWereMet())
}

func TestOracleGaussSequenceRepairRefreshesFailedAdvance(t *testing.T) {
	for _, next := range []int64{600, 1500} {
		t.Run(fmt.Sprint(next), func(t *testing.T) {
			w, m, obj := oracleGaussRepairObject(t, false)
			oracleGaussPendingAdvance(&obj, 501)
			expectGaussRepairPlan(m, next)
			if next < 1000 {
				expectGaussRepairPlan(m, next)
				m.ExpectExec(regexp.QuoteMeta(oracleGaussSetval("App", obj.TargetName, 1000))).WillReturnResult(sqlmock.NewResult(0, 0))
				expectGaussRepairState(m, 1000)
			} else {
				expectGaussRepairColumn(m, true)
			}
			out, err := ExecuteRepair(context.Background(), w, obj, obj.Units, nil)
			require.NoError(t, err)
			require.Equal(t, obj.Units[:2], out[:2])
			if next < 1000 {
				require.Len(t, out, 3)
				require.Equal(t, oracleGaussSetval("App", obj.TargetName, 1000), out[2].SQL)
				require.Equal(t, "succeeded", out[2].Status)
			} else {
				require.Len(t, out, 2)
			}
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}

func TestOracleGaussSequenceRepairFinalVerificationIsRetryable(t *testing.T) {
	w, m, obj := oracleGaussRepairObject(t, false)
	oracleGaussPendingAdvance(&obj, 501)
	expectGaussRepairPlan(m, 1500)
	expectGaussRepairColumn(m, false)
	ctx := context.Background()
	out, err := ExecuteRepair(ctx, w, obj, obj.Units, nil)
	require.ErrorContains(t, err, "核验")
	require.Equal(t, OracleGaussSequenceRetrySQL, out[2].SQL)
	require.Equal(t, "failed", out[2].Status)
	obj.Units = out
	expectGaussRepairPlan(m, 1500)
	expectGaussRepairColumn(m, true)
	out, err = ExecuteRepair(ctx, w, obj, obj.Units, nil)
	require.NoError(t, err)
	require.Equal(t, obj.Units[:2], out)
	require.NoError(t, m.ExpectationsWereMet())
}

func TestOracleGaussRecoveryAdvancesOnlyBoundSequence(t *testing.T) {
	w, m, obj := oracleGaussRepairObject(t, true)
	ctx := context.Background()
	seqs := []source.SequenceInfo{*obj.Sequence}
	// Missing bindings belong to the sequence object repair. No CREATE is run.
	expectGaussRepairColumn(m, false)
	require.NoError(t, CalibrateRecovery(ctx, w, obj.Table, seqs))
	// A newer sequence must stay untouched.
	expectGaussRepairPlan(m, 1500)
	require.NoError(t, CalibrateRecovery(ctx, w, obj.Table, seqs))
	// Check both the cached proposal and the live state immediately before setval.
	expectGaussRepairPlan(m, 150)
	expectGaussRepairPlan(m, 150)
	m.ExpectExec(regexp.QuoteMeta(oracleGaussSetval("App", obj.TargetName, 1000))).WillReturnResult(sqlmock.NewResult(0, 0))
	expectGaussRepairState(m, 1000)
	require.NoError(t, CalibrateRecovery(ctx, w, obj.Table, seqs))
	m.ExpectQuery("SELECT pg_catalog.format_type").WillReturnRows(sqlmock.NewRows([]string{"type", "kind", "owned", "default", "expected", "reusable"}).
		AddRow("bigint", "S", true, "nextval('other'::regclass)", "nextval('s'::regclass)", true))
	require.ErrorContains(t, CalibrateRecovery(ctx, w, obj.Table, seqs), "DEFAULT")
	require.NoError(t, m.ExpectationsWereMet())
}

func TestOracleGaussRepairInspectionNeedsBindingAndSafeNext(t *testing.T) {
	w, m, obj := oracleGaussRepairObject(t, false)
	for _, tc := range []struct {
		next int64
		want string
	}{{0, "failed"}, {999, "failed"}, {1000, "succeeded"}} {
		if tc.next == 0 {
			expectGaussRepairColumn(m, false)
		} else {
			expectGaussRepairPlan(m, tc.next)
		}
		result, err := InspectRepair(context.Background(), w, obj)
		require.NoError(t, err)
		require.Equal(t, tc.want, result.Status)
	}
	require.NoError(t, m.ExpectationsWereMet())
}

func TestOracleGaussSequenceRepairPersistsFreshStepBeforeExecution(t *testing.T) {
	w, m, obj := oracleGaussRepairObject(t, false)
	oracleGaussPendingAdvance(&obj, 501)
	expectGaussRepairPlan(m, 600)
	expectGaussRepairPlan(m, 600)
	out, err := ExecuteRepair(context.Background(), w, obj, obj.Units, func(u []repair.Unit) error {
		require.Equal(t, "running", u[2].Status)
		return fmt.Errorf("ledger offline")
	})
	require.ErrorContains(t, err, "ledger offline")
	require.Equal(t, "pending", out[2].Status)
	require.Equal(t, oracleGaussSetval("App", obj.TargetName, 1000), out[2].SQL)
	obj.Units = out
	expectGaussRepairPlan(m, 600)
	expectGaussRepairPlan(m, 600)
	m.ExpectExec(regexp.QuoteMeta(out[2].SQL)).WillReturnError(fmt.Errorf("setval denied"))
	out, err = ExecuteRepair(context.Background(), w, obj, obj.Units, nil)
	require.ErrorContains(t, err, "setval denied")
	require.Equal(t, "failed", out[2].Status)
	require.Contains(t, out[2].Error, "setval denied")
	require.NoError(t, m.ExpectationsWereMet())
}

func TestOracleGaussRepairPreservesCommittedCreate(t *testing.T) {
	w, m, obj := oracleGaussRepairObject(t, false)
	obj.Units[0].Status, obj.Units[0].Selected = "succeeded", false
	obj.Units[1].Status = "failed"
	ctx := context.Background()
	expectGaussRepairPlan(m, 0)
	_, err := ExecuteRepair(ctx, w, obj, obj.Units, nil)
	require.ErrorContains(t, err, "禁止重新创建")
	// An earlier attempt created the generator but failed before binding it.
	m.ExpectQuery("SELECT pg_catalog.format_type").WillReturnRows(sqlmock.NewRows([]string{"type", "kind", "owned", "default", "expected", "reusable"}).
		AddRow("bigint", "S", nil, nil, "nextval('s'::regclass)", true))
	m.ExpectQuery(`SELECT MAX\("ID"\) FROM "App"."Orders"`).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(999))
	expectGaussRepairState(m, 501)
	for _, u := range obj.Units[1:] {
		m.ExpectExec(regexp.QuoteMeta(u.SQL)).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	expectGaussRepairPlan(m, 501)
	m.ExpectExec(regexp.QuoteMeta(oracleGaussSetval("App", obj.TargetName, 1000))).WillReturnResult(sqlmock.NewResult(0, 0))
	expectGaussRepairState(m, 1000)
	out, err := ExecuteRepair(ctx, w, obj, obj.Units, nil)
	require.NoError(t, err)
	require.Len(t, out, 4)
	require.Equal(t, obj.Units[0], out[0])
	require.Equal(t, "succeeded", out[3].Status)
	obj.Units = out
	require.NoError(t, ValidateOracleGaussSequenceRepair(obj, out, "gaussdb"))
	require.NoError(t, m.ExpectationsWereMet())
}
