package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/store"
	"github.com/stretchr/testify/require"
)

func oracleGaussRepairFixture(next int64) repair.Object {
	d := dialect.NewPostgres("gaussdb")
	seq := source.SequenceInfo{TableName: "Orders", ColumnName: "ID", StartValue: 12,
		OracleGauss: &source.OracleGaussSequence{Name: "S", ChangeOwner: true}}
	o := repair.Object{ID: "orders-sequence", Kind: "sequence", Schema: "App", Table: seq.TableName,
		Sequence: &seq, TargetName: dialect.SequenceName(d, seq), Status: "failed", Error: "previous failure"}
	// The target sequence exists and the column binding already succeeded.
	ss := d.SequenceStatements(o.Schema, seq, o.Schema)[1:]
	ss = append(ss, dialect.Statement{SQL: fmt.Sprintf(`SELECT setval('"App"."seq_Orders_ID"'::regclass, %d, false)`, next)})
	o.DDL = dialect.JoinSQL(ss)
	for i, s := range ss {
		o.Units = append(o.Units, repair.Unit{ID: fmt.Sprintf("step-%d", i+1), SQL: s.SQL, OriginalSQL: s.SQL, Status: "succeeded"})
	}
	last := &o.Units[len(o.Units)-1]
	last.Status, last.Selected = "failed", true
	return o
}

func TestOracleGaussSequenceRepairValidation(t *testing.T) {
	o := oracleGaussRepairFixture(501)
	require.NoError(t, validateRepairObjectUnits(o, "gaussdb"))
	require.NoError(t, validateRepairObjectScope(o, o.Units, "gaussdb"))
	require.Error(t, validateRepairObjectUnits(o, "postgres"))
	require.Error(t, validateRepairObjectScope(o, o.Units, "postgres"))

	last := len(o.Units) - 1
	edited := slices.Clone(o.Units)
	edited[last].SQL = strings.Replace(edited[last].SQL, "501", "502", 1)
	edited[last].OriginalSQL = edited[last].SQL
	require.Error(t, validateRepairObjectScope(o, edited, "gaussdb"))

	for name, mutate := range map[string]func(*repair.Object){
		"manual":          func(o *repair.Object) { o.ManualSQL = true },
		"missing binding": func(o *repair.Object) { o.Units = o.Units[1:] },
		"edited value":    func(o *repair.Object) { o.Units[last].SQL = edited[last].SQL },
		"other sequence": func(o *repair.Object) {
			u := &o.Units[last]
			u.SQL = strings.Replace(u.SQL, "seq_Orders_ID", "seq_Users_ID", 1)
			u.OriginalSQL = u.SQL
		},
		"extra SQL": func(o *repair.Object) {
			u := &o.Units[last]
			u.SQL += "; SELECT 1"
			u.OriginalSQL = u.SQL
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := oracleGaussRepairFixture(501)
			mutate(&bad)
			require.Error(t, validateRepairObjectUnits(bad, "gaussdb"))
			require.Error(t, validateRepairObjectScope(bad, bad.Units, "gaussdb"))
		})
	}
	o.Units[last].Selected = false
	require.Error(t, validateRepairObjectUnits(o, "gaussdb"))
}

func TestOracleGaussSequenceRepairPersistsRecalculatedDDL(t *testing.T) {
	db := repairPersistenceDB(t)
	require.NoError(t, db.AutoMigrate(&store.MigrationRepairAttempt{}, &store.MigrationRepairLock{}))
	saved := oracleGaussRepairFixture(501)
	a := &store.MigrationRepairAttempt{ID: "retry", JobID: "job", ObjectID: saved.ID, Kind: "ddl", Status: "running"}
	require.NoError(t, db.Create(a).Error)
	require.NoError(t, db.Create(&store.MigrationRepairObject{JobID: a.JobID, ObjectID: saved.ID, ObjectJSON: repairJSON(saved)}).Error)
	read := func() repair.Object {
		t.Helper()
		row, err := store.GetMigrationRepairObject(a.JobID, saved.ID)
		require.NoError(t, err)
		var o repair.Object
		require.NoError(t, json.Unmarshal([]byte(row.ObjectJSON), &o))
		return o
	}

	plan := oracleGaussRepairFixture(1000)
	last := &plan.Units[len(plan.Units)-1]
	last.Status = "running"
	require.NoError(t, persistRepairProgress(a, saved, plan.Units, nil))
	running := read()
	require.Equal(t, plan.DDL, running.DDL)
	require.Empty(t, running.Error)

	last.Status, last.Selected = "succeeded", false
	verification := errors.New("verification failed")
	plan.Units = append(plan.Units, repair.Unit{ID: "verify", SQL: target.OracleGaussSequenceRetrySQL,
		OriginalSQL: target.OracleGaussSequenceRetrySQL, Status: "failed", Selected: true, Error: verification.Error()})
	a.UnitsJSON = repairJSON(plan.Units)
	finishRepair(a, saved, verification)
	failed := read()
	require.Equal(t, "failed", failed.Status)
	require.Equal(t, verification.Error(), failed.Error)
	require.Equal(t, plan.DDL, failed.DDL)
	require.Equal(t, plan.Units, failed.Units)
	require.NoError(t, validateRepairObjectUnits(failed, "gaussdb"))
	require.NoError(t, validateRepairObjectScope(failed, failed.Units, "gaussdb"))
}

func TestOracleGaussSequenceRepairPreservesOtherPlans(t *testing.T) {
	for _, manual := range []bool{false, true} {
		o := oracleGaussRepairFixture(501)
		o.ManualSQL = manual
		if !manual {
			o.Sequence.OracleGauss = nil
		}
		require.Error(t, validateRepairObjectUnits(o, "gaussdb"))
		o.DDL = "original DDL"
		refreshOracleGaussRepairDDL(&o)
		require.Equal(t, "original DDL", o.DDL)
		require.Equal(t, "previous failure", o.Error)
	}
}
