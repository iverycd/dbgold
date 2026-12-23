package target

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

const fallbackSample = "01234567-89ab-cdef-0123-456789abcdef"

func expectUUIDDependencyMissing(m sqlmock.Sqlmock) {
	expectUUIDSavepoint(m)
	m.ExpectQuery(`SELECT EXISTS .*p.oid=\$1::regprocedure::oid`).
		WithArgs(`"app"."get_uuid"()`, "app", "character varying").
		WillReturnError(&pq.Error{Code: "42883", Message: "missing get_uuid"})
	expectUUIDProbe(m, true)
}

func expectUUIDFallbackQuery(m sqlmock.Sqlmock) *sqlmock.ExpectedQuery {
	for _, name := range []string{"uuid", "sys_guid", "gen_random_uuid", "uuid_generate_v4"} {
		expectUUIDCandidate(m, name, "", "", nil)
	}
	expectUUIDSavepoint(m)
	return m.ExpectQuery(`^SELECT CAST\("pg_catalog"\.md5\(.*"pg_catalog"\.clock_timestamp\(\).*"pg_catalog"\.pg_backend_pid\(\).* AS "pg_catalog"\.uuid\)::varchar FROM .*UNION ALL SELECT 2.*$`)
}

func expectUUIDFallback(m sqlmock.Sqlmock) {
	expectUUIDFallbackQuery(m).WillReturnRows(sqlmock.NewRows([]string{"guid"}).
		AddRow(fallbackSample).AddRow("11234567-89ab-cdef-0123-456789abcdef"))
	expectUUIDProbe(m, false)
}

func TestUUIDFallbackIndependentFunctions(t *testing.T) {
	for _, product := range []string{"gaussdb", "vastbase", "gbase", "seabox"} {
		for _, name := range []string{"get_uuid", "newid"} {
			t.Run(product+"/"+name, func(t *testing.T) {
				w, m := repairPGMock(t)
				w.dbType = product
				if name == "get_uuid" {
					expectUUIDMissing(m, "app")
				} else {
					expectBuiltinMissingForInitialization(m, "app", compatibilityFunctionSpec{name: name})
					expectUUIDDependencyMissing(m)
				}
				expectUUIDFallback(m)
				ddl := uuidFallbackFunctionDDL("app", name, "pg_catalog")
				m.ExpectExec(regexp.QuoteMeta(ddl)).WillReturnResult(sqlmock.NewResult(0, 0))
				m.ExpectCommit()

				report, err := EnsureCompatibilityFunctions(context.Background(), w, CompatibilityRoutineNames{Functions: []string{name}})
				require.NoError(t, err)
				require.Equal(t, 1, report.Created)
				require.Len(t, report.Items, 1)
				require.Equal(t, uuidFallbackGenerator, report.Items[0].Generator)
				require.Equal(t, ddl, report.Items[0].DDL)
				require.Contains(t, ddl, "RETURNS varchar LANGUAGE plpgsql VOLATILE")
				require.Equal(t, 1, strings.Count(ddl, `"pg_catalog".md5(`))
				require.GreaterOrEqual(t, strings.Count(ddl, `"pg_catalog".random()`), 2)
				require.Empty(t, report.Extensions)
				require.NoError(t, m.ExpectationsWereMet())
			})
		}
	}
}

func TestUUIDFallbackIndependentProcedures(t *testing.T) {
	for _, name := range []string{"createpvi", "copyprocessversion"} {
		t.Run(name, func(t *testing.T) {
			w, m := repairPGMock(t)
			m.ExpectBegin()
			if name == "copyprocessversion" {
				for _, dep := range []string{"convertguid", "convertguidlist"} {
					expectCompatibilityDependency(m, "app", dep, "character varying,character varying", "character varying")
				}
			}
			expectUUIDDependencyMissing(m)
			expectUUIDFallback(m)
			m.ExpectRollback()

			tx, err := w.db.Begin()
			require.NoError(t, err)
			report := &CompatibilityFunctionsReport{Items: []CompatibilityFunctionResult{{Name: name}}}
			build, err := prepareCompatibilityProcedureDDL(context.Background(), tx, "app", "pg_catalog", "gaussdb", compatibilityProcedureSpec{name: name}, report)
			require.NoError(t, err)
			require.Equal(t, uuidFallbackGenerator, report.Items[0].Generator)
			require.Empty(t, report.Extensions)
			for _, native := range []bool{false, true} {
				ddl := build(native)
				require.NotContains(t, ddl, "get_uuid")
				expression := uuidFallbackExpression("pg_catalog")
				if name == "createpvi" {
					// Individual assignments include the cast. Dynamic row
					// projections insert the expression as a separate fragment.
					require.Equal(t, 5, strings.Count(ddl, "SELECT "+expression+"::varchar"))
					require.Equal(t, 2, strings.Count(ddl, sqlFunctionBody(expression)))
				} else {
					require.Equal(t, 1, strings.Count(ddl, expression+"::varchar"))
					require.Equal(t, 11, strings.Count(ddl, "||uuid_expression_sql||"))
				}
			}
			require.NoError(t, tx.Rollback())
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}

func TestUUIDFallbackRejectsUnusableSamples(t *testing.T) {
	sqlErr := &pq.Error{Code: "42883", Message: "md5 is unavailable"}
	for _, tc := range []struct {
		name string
		rows *sqlmock.Rows
		want string
	}{
		{"null", sqlmock.NewRows([]string{"guid"}).AddRow(nil), "36 位"},
		{"malformed", sqlmock.NewRows([]string{"guid"}).AddRow(strings.ToUpper(fallbackSample)), "36 位"},
		{"duplicate", sqlmock.NewRows([]string{"guid"}).AddRow(fallbackSample).AddRow(fallbackSample), "重复"},
		{"incomplete", sqlmock.NewRows([]string{"guid"}).AddRow(fallbackSample), "实际 1 行"},
		{"sql_error", nil, "md5 is unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, m := repairPGMock(t)
			expectUUIDMissing(m, "app")
			query := expectUUIDFallbackQuery(m)
			if tc.rows == nil {
				query.WillReturnError(sqlErr)
			} else {
				query.WillReturnRows(tc.rows)
			}
			expectUUIDProbe(m, true)
			m.ExpectRollback()
			report, err := ensurePGUUIDCompatibility(context.Background(), w.db, "app", "gaussdb")
			require.ErrorContains(t, err, tc.want)
			if tc.rows == nil {
				require.ErrorIs(t, err, sqlErr)
			}
			require.ErrorContains(t, err, "uuid_generate_v4")
			require.Equal(t, 1, report.Failed)
			require.Empty(t, report.Items[0].DDL)
			require.Empty(t, report.Extensions)
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}

func TestUUIDFallbackPreservesProbeErrors(t *testing.T) {
	for _, stage := range []string{"catalog", "sample", "cleanup"} {
		t.Run(stage, func(t *testing.T) {
			w, m := repairPGMock(t)
			expectUUIDMissing(m, "app")
			var cause error
			switch stage {
			case "catalog":
				cause = &pq.Error{Code: "42501", Message: "catalog read denied"}
				expectUUIDSavepoint(m)
				m.ExpectQuery("SELECT n.nspname,t.typname FROM .*pg_proc").WillReturnError(cause)
				expectUUIDProbe(m, true)
			case "sample":
				cause = &pq.Error{Code: "57014", Message: "query canceled"}
				expectUUIDCandidate(m, "uuid", "pg_catalog", "uuid", cause)
			case "cleanup":
				cause = errors.New("savepoint release failed")
				expectUUIDSavepoint(m)
				m.ExpectQuery("SELECT n.nspname,t.typname FROM .*pg_proc").WillReturnRows(sqlmock.NewRows([]string{"schema", "type"}))
				m.ExpectExec("RELEASE SAVEPOINT uuid_probe").WillReturnError(cause)
			}
			m.ExpectRollback()
			report, err := ensurePGUUIDCompatibility(context.Background(), w.db, "app", "vastbase")
			require.ErrorIs(t, err, cause)
			require.Equal(t, 1, report.Failed)
			require.Empty(t, report.Items[0].DDL)
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}

func TestUUIDFallbackNativeByteaProcedureEvaluatesOnce(t *testing.T) {
	for _, length := range []int{16, 32} {
		w, m := repairPGMock(t)
		m.ExpectBegin()
		expectUUIDDependencyMissing(m)
		expectUUIDCandidate(m, "uuid", "pg_catalog", "uuid", &pq.Error{Code: "42501", Message: "execute denied"})
		expectUUIDSavepoint(m)
		m.ExpectQuery("SELECT n.nspname,t.typname FROM .*pg_proc").WithArgs("sys_guid", "pg_catalog", "app").
			WillReturnRows(sqlmock.NewRows([]string{"schema", "type"}).AddRow("pg_catalog", "bytea"))
		expectUUIDProbe(m, false)
		expectUUIDSavepoint(m)
		m.ExpectQuery(`SELECT .*octet_length\(v\).* FROM \(SELECT "pg_catalog"."sys_guid"\(\) AS v OFFSET 0\)`).
			WillReturnRows(sqlmock.NewRows([]string{"sample", "length"}).AddRow("0123456789abcdef0123456789abcdef", length))
		expectUUIDProbe(m, false)
		m.ExpectRollback()
		tx, err := w.db.Begin()
		require.NoError(t, err)
		report := &CompatibilityFunctionsReport{Items: []CompatibilityFunctionResult{{Name: "createpvi"}}}
		expression, err := compatibilityProcedureUUIDExpression(context.Background(), tx, "app", "pg_catalog", "seabox", report)
		require.NoError(t, err)
		require.Equal(t, 1, strings.Count(expression, `"pg_catalog"."sys_guid"()`))
		require.NotContains(t, expression, "SELECT")
		if length == 16 {
			require.Contains(t, expression, "encode(")
		} else {
			require.Contains(t, expression, "convert_from(")
		}
		require.NoError(t, tx.Rollback())
		require.NoError(t, m.ExpectationsWereMet())
	}
}
