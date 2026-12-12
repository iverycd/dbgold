package target

import (
	"errors"
	"regexp"
	"testing"

	"dbgold/datamigrate/repair"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func pgFamilyRetryObject() repair.Object {
	o := repair.Object{PGFamily: true, ID: "f", Schema: "app", Kind: "function", TargetName: "f()", Status: "failed"}
	for i, q := range []string{
		`CREATE FUNCTION "app"."f"() RETURNS integer LANGUAGE plpgsql AS $$BEGIN PERFORM 1; RETURN 2; END;$$`,
		`ALTER FUNCTION "app"."f"() OWNER TO "app"`,
	} {
		o.Units = append(o.Units, repair.Unit{ID: []string{"step-1", "step-2"}[i], SQL: q, OriginalSQL: q,
			Status: []string{"rolled_back", "failed"}[i], Selected: true})
	}
	o.PGFamilyFingerprint = o.PGFamilyDigest()
	return o
}

func TestRepairPGFamilyAtomicProgram(t *testing.T) {
	for _, product := range pgSequenceProducts {
		t.Run(product, func(t *testing.T) {
			base, m := repairPGMock(t)
			w := pgSequenceWriter(base.db, "app", product)
			o := pgFamilyRetryObject()
			m.ExpectBegin()
			m.ExpectExec(regexp.QuoteMeta(`SET LOCAL search_path TO "app"`)).WillReturnResult(sqlmock.NewResult(0, 0))
			for _, unit := range o.Units {
				m.ExpectExec("^" + regexp.QuoteMeta(unit.SQL) + "$").WillReturnResult(sqlmock.NewResult(0, 0))
			}
			m.ExpectCommit()
			var snapshots [][]repair.Unit
			out, err := ExecuteRepair(t.Context(), w, o, o.Units, func(s []repair.Unit) error {
				snapshots = append(snapshots, s)
				return nil
			})
			require.NoError(t, err)
			require.Len(t, snapshots, 5)
			require.Equal(t, "running", snapshots[3][0].Status)
			require.Equal(t, "running", snapshots[3][1].Status)
			require.Equal(t, out, snapshots[4])
			require.Equal(t, "succeeded", out[0].Status)
			require.Equal(t, "succeeded", out[1].Status)
			require.Equal(t, pgFamilyRetryObject(), o)
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}

func TestRepairPGFamilySequenceStateFollowsCreation(t *testing.T) {
	o := pgFamilyRetryObject()
	o.Kind, o.TargetName = "sequence", "s"
	o.Units[0].SQL = `CREATE SEQUENCE "app"."s" INCREMENT BY 3`
	o.Units[1].SQL = `SELECT setval('"app"."s"'::regclass, 15, true)`
	for i := range o.Units {
		o.Units[i].OriginalSQL = o.Units[i].SQL
	}
	o.PGFamilyFingerprint = o.PGFamilyDigest()
	require.NoError(t, ValidatePGFamilyRepair(o, o.Units))
	o.Units = o.Units[1:]
	o.PGFamilyFingerprint = o.PGFamilyDigest()
	require.ErrorContains(t, ValidatePGFamilyRepair(o, o.Units), "不是可重试的对象 DDL")
}

func TestRepairPGFamilyRejection(t *testing.T) {
	for _, reason := range []string{"manual", "missing flag", "diagnostic", "fingerprint", "object status", "edited", "original",
		"reordered", "omitted", "skipped", "destructive", "saved destructive", "drop", "unknown", "running", "succeeded",
		"status mismatch", "target", "schema"} {
		t.Run(reason, func(t *testing.T) {
			w, m := repairPGMock(t)
			o := pgFamilyRetryObject()
			units := repair.AttemptUnits(o.Units)
			want := "PG 内核互迁"
			switch reason {
			case "manual":
				o.ManualSQL = true
			case "missing flag":
				o.PGFamily, o.ManualSQL = false, true
			case "diagnostic":
				o.DiagnosticOnly = true
			case "fingerprint":
				o.TargetName = "g()"
			case "object status":
				o.Status = "unknown"
			case "edited":
				units[0].SQL += "; SELECT 1"
			case "original":
				units[0].OriginalSQL += " "
			case "reordered":
				units[0], units[1] = units[1], units[0]
			case "omitted":
				units = units[1:]
			case "skipped":
				units[1].Selected = false
			case "destructive":
				units[0].Destructive = true
			case "saved destructive":
				o.Units[0].Destructive = true
			case "drop":
				o.Units[0].SQL = "DROP TABLE app.t"
				o.Units[0].OriginalSQL = o.Units[0].SQL
				o.PGFamilyFingerprint = o.PGFamilyDigest()
				units = repair.AttemptUnits(o.Units)
			case "unknown", "running", "succeeded":
				o.Units[1].Status, units[1].Status = reason, reason
			case "status mismatch":
				units[0].Status = "pending"
			case "target":
				w.dbType = "mysql"
			case "schema":
				w.schema, want = "App", "schema"
			}
			_, err := ExecuteRepair(t.Context(), w, o, units, nil)
			require.ErrorContains(t, err, want)
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}

func TestRepairPGFamilyFailure(t *testing.T) {
	for _, failure := range []string{"persist", "driver", "commit"} {
		t.Run(failure, func(t *testing.T) {
			w, m := repairPGMock(t)
			o := pgFamilyRetryObject()
			m.ExpectBegin()
			m.ExpectExec(regexp.QuoteMeta(`SET LOCAL search_path TO "app"`)).WillReturnResult(sqlmock.NewResult(0, 0))
			var cause error = errors.New("checkpoint write failure")
			var onStep func([]repair.Unit) error
			if failure == "persist" {
				onStep = func([]repair.Unit) error { return cause }
				m.ExpectRollback()
			} else {
				m.ExpectExec(regexp.QuoteMeta(o.Units[0].SQL)).WillReturnResult(sqlmock.NewResult(0, 0))
				second := m.ExpectExec(regexp.QuoteMeta(o.Units[1].SQL))
				if failure == "driver" {
					cause = &pq.Error{Code: "42501", Message: "permission denied for role app"}
					second.WillReturnError(cause)
					m.ExpectRollback()
				} else {
					second.WillReturnResult(sqlmock.NewResult(0, 0))
					cause = errors.New("connection lost on commit")
					m.ExpectCommit().WillReturnError(cause)
				}
			}
			out, err := ExecuteRepair(t.Context(), w, o, o.Units, onStep)
			require.ErrorIs(t, err, cause)
			switch failure {
			case "persist":
				require.Equal(t, "pending", out[0].Status)
			case "driver":
				require.Equal(t, "rolled_back", out[0].Status)
				require.Equal(t, "failed", out[1].Status)
				require.NotNil(t, out[1].DriverError)
				require.Contains(t, out[1].Error, "permission denied")
			case "commit":
				require.Equal(t, "unknown", out[0].Status)
				require.Equal(t, "unknown", out[1].Status)
			}
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}
