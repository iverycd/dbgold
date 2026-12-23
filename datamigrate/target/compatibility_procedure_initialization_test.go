package target

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func expectProcedureHeaderForInitialization(m sqlmock.Sqlmock, schema string) {
	expectUUIDHeader(m, schema)
	m.ExpectQuery(`SELECT EXISTS .*pg_attribute.*attname='prokind'`).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
}

func procedureMetadataRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"oid", "defaults", "variadic", "modes"})
}

func expectProcedureMissingForInitialization(m sqlmock.Sqlmock, schema string, specs ...compatibilityProcedureSpec) {
	spec := compatibilityProcedureSpecs[0]
	if len(specs) > 0 {
		spec = specs[0]
	}
	expectProcedureHeaderForInitialization(m, schema)
	m.ExpectQuery(regexp.QuoteMeta(`SELECT p.oid,p.pronargdefaults,p.provariadic,COALESCE("pg_catalog".array_to_string`)).
		WithArgs(schema, spec.name).WillReturnRows(procedureMetadataRows())
	expectUUIDSavepoint(m)
	m.ExpectQuery(regexp.QuoteMeta(`SELECT $1::regprocedure::oid`)).
		WithArgs(qualifiedFunction(schema, spec.name) + "(" + spec.identityArguments() + ")").
		WillReturnError(&pq.Error{Code: "42883", Message: "procedure does not exist"})
	expectUUIDProbe(m, true)
	expectBuiltinNoConflictsForInitialization(m, schema, spec.name, 0)
	switch spec.name {
	case "createpvi":
		expectCompatibilityDependency(m, schema, "get_uuid", "", "character varying")
	case "automarkcount":
		expectCompatibilityDependency(m, schema, "getdate", "", "timestamp without time zone")
	case "copyprocessversion":
		expectCompatibilityDependency(m, schema, "convertguid", "character varying,character varying", "character varying")
		expectCompatibilityDependency(m, schema, "convertguidlist", "character varying,character varying", "character varying")
		expectCompatibilityDependency(m, schema, "get_uuid", "", "character varying")
	case "pastat":
		expectCompatibilityDependency(m, schema, demo2PAInfoCountSpec.name, strings.Join(demo2PAInfoCountSpec.inputs, ","), "integer")
	}
}

func expectProcedureCreatedForInitialization(m sqlmock.Sqlmock, schema, product string, createErr error, specs ...compatibilityProcedureSpec) {
	spec := compatibilityProcedureSpecs[0]
	if len(specs) > 0 {
		spec = specs[0]
	}
	expectProcedureMissingForInitialization(m, schema, spec)
	if spec.writableCTE {
		expectProcedureWritableCTEForInitialization(m, nil)
	}
	expectUUIDSavepoint(m)
	native := product == "gaussdb" || product == "vastbase" || product == "gbase" || product == "seabox"
	create := m.ExpectExec(regexp.QuoteMeta(spec.ddl(schema, "pg_catalog", native)))
	if createErr != nil {
		create.WillReturnError(createErr)
		expectUUIDProbe(m, true)
		m.ExpectRollback()
	} else {
		create.WillReturnResult(sqlmock.NewResult(0, 0))
		expectUUIDProbe(m, false)
		m.ExpectCommit()
	}
}

func expectProcedureWritableCTEForInitialization(m sqlmock.Sqlmock, planErr error) {
	expectWorkflowPlan(m, planErr)
	expectWorkflowCleanup(m)
}

func expectWorkflowPlan(m sqlmock.Sqlmock, planErr error) {
	m.ExpectExec("SAVEPOINT procedure_capability_probe").WillReturnResult(sqlmock.NewResult(0, 0))
	for range 2 {
		m.ExpectExec(`^CREATE TEMP TABLE "dbgold_procedure_probe_[0-9]+_[0-9]+" \(probe_id varchar\)$`).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	expectUUIDSavepoint(m)
	plan := m.ExpectExec(`EXPLAIN WITH moved AS \(DELETE FROM pg_temp\..*RETURNING src.probe_id\), archived AS \(INSERT INTO pg_temp\..*RETURNING 1\) SELECT \(SELECT "pg_catalog"\.count\(\*\) FROM moved\),\(SELECT "pg_catalog"\.count\(\*\) FROM archived\)`)
	if planErr == nil {
		plan.WillReturnResult(sqlmock.NewResult(0, 0))
	} else {
		plan.WillReturnError(planErr)
	}
	expectUUIDProbe(m, planErr != nil)
}

func expectWorkflowCleanup(m sqlmock.Sqlmock) {
	m.ExpectExec("ROLLBACK TO SAVEPOINT procedure_capability_probe").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectExec("RELEASE SAVEPOINT procedure_capability_probe").WillReturnResult(sqlmock.NewResult(0, 0))
}

func expectProcedureReusedForInitialization(m sqlmock.Sqlmock, schema string, specs ...compatibilityProcedureSpec) {
	spec := compatibilityProcedureSpecs[0]
	if len(specs) > 0 {
		spec = specs[0]
	}
	expectProcedureHeaderForInitialization(m, schema)
	m.ExpectQuery(regexp.QuoteMeta(`SELECT p.oid,p.pronargdefaults,p.provariadic,COALESCE("pg_catalog".array_to_string`)).
		WithArgs(schema, spec.name).WillReturnRows(procedureMetadataRows().AddRow(88, spec.minDefaults, 0, spec.modes))
	expectBuiltinNoConflictsForInitialization(m, schema, spec.name, 88)
	expectUUIDSavepoint(m)
	m.ExpectQuery(regexp.QuoteMeta(`SELECT * FROM "pg_catalog".pg_get_functiondef($1::oid)`)).
		WithArgs(int64(88)).WillReturnRows(sqlmock.NewRows([]string{"ddl"}).AddRow("EXISTING PROCEDURE"))
	expectUUIDProbe(m, false)
	m.ExpectRollback()
}

func TestProcedureInitializationCreatesWithoutCallingBusinessCode(t *testing.T) {
	for _, spec := range compatibilityProcedureSpecs {
		t.Run(spec.name, func(t *testing.T) {
			for _, product := range []string{"postgres", "kingbase", "highgo", "gaussdb", "vastbase", "gbase", "seabox"} {
				t.Run(product, func(t *testing.T) {
					w, mock := repairPGMock(t)
					expectProcedureCreatedForInitialization(mock, "app", product, nil, spec)
					report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", product, spec)
					require.NoError(t, err)
					require.Equal(t, 1, report.Created)
					require.Equal(t, "procedure", report.Items[0].Kind)
					require.Equal(t, spec.signature, report.Items[0].Signature)
					require.NotEmpty(t, report.Items[0].DDL)
					require.NoError(t, mock.ExpectationsWereMet())
				})
			}
		})
	}
}

func TestProcedureHeaderFallbackOnlyOnSyntaxError(t *testing.T) {
	for _, spec := range compatibilityProcedureSpecs {
		t.Run(spec.name, func(t *testing.T) {
			for _, sample := range []struct {
				product string
				native  bool
			}{{"postgres", false}, {"gaussdb", true}} {
				t.Run(sample.product, func(t *testing.T) {
					w, mock := repairPGMock(t)
					expectProcedureMissingForInitialization(mock, "app", spec)
					if spec.writableCTE {
						expectProcedureWritableCTEForInitialization(mock, nil)
					}
					expectUUIDSavepoint(mock)
					mock.ExpectExec(regexp.QuoteMeta(spec.ddl("app", "pg_catalog", sample.native))).
						WillReturnError(&pq.Error{Code: "42601", Message: "unsupported procedure header"})
					expectUUIDProbe(mock, true)
					expectUUIDSavepoint(mock)
					fallback := spec.ddl("app", "pg_catalog", !sample.native)
					mock.ExpectExec(regexp.QuoteMeta(fallback)).WillReturnResult(sqlmock.NewResult(0, 0))
					expectUUIDProbe(mock, false)
					mock.ExpectCommit()
					report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", sample.product, spec)
					require.NoError(t, err)
					require.Equal(t, 1, report.Created)
					require.Equal(t, fallback, report.Items[0].DDL)
					require.Empty(t, report.Items[0].Stage)
					require.NoError(t, mock.ExpectationsWereMet())
				})
			}
			for _, code := range []string{"42501", "42P01", "42703", "42883"} {
				t.Run(code, func(t *testing.T) {
					w, mock := repairPGMock(t)
					expectProcedureCreatedForInitialization(mock, "app", "postgres", &pq.Error{Code: pq.ErrorCode(code), Message: "creation rejected"}, spec)
					report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", "postgres", spec)
					require.Error(t, err)
					require.Equal(t, code, compatibilitySQLState(err))
					require.Equal(t, 1, report.Failed)
					require.NoError(t, mock.ExpectationsWereMet())
				})
			}
		})
	}
}

func TestProcedureSavepointFailureDoesNotReportCreateFailure(t *testing.T) {
	for _, scenario := range []string{"before", "rollback", "release"} {
		t.Run(scenario, func(t *testing.T) {
			w, mock := repairPGMock(t)
			spec := compatibilityProcedureSpecs[0]
			expectProcedureMissingForInitialization(mock, "app", spec)
			expectProcedureWritableCTEForInitialization(mock, nil)
			cause := errors.New("savepoint failed")
			if scenario == "before" {
				mock.ExpectExec("SAVEPOINT uuid_probe").WillReturnError(cause)
			} else {
				expectUUIDSavepoint(mock)
				create := mock.ExpectExec(regexp.QuoteMeta(spec.ddl("app", "pg_catalog", false)))
				if scenario == "rollback" {
					create.WillReturnError(&pq.Error{Code: "42601", Message: "rejected"})
					mock.ExpectExec("ROLLBACK TO SAVEPOINT uuid_probe").WillReturnError(cause)
				} else {
					create.WillReturnResult(sqlmock.NewResult(0, 0))
					mock.ExpectExec("RELEASE SAVEPOINT uuid_probe").WillReturnError(cause)
				}
			}
			mock.ExpectRollback()
			report, err := ensurePGProcedureSpecCompatibility(t.Context(), w.db, "app", "postgres", spec)
			require.ErrorIs(t, err, cause)
			require.Equal(t, 1, report.Failed)
			require.Empty(t, report.Items[0].Stage)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestProcedureWritableCTEUnsupportedDoesNotCreateOrCallProcedure(t *testing.T) {
	for _, spec := range compatibilityProcedureSpecs {
		if !spec.writableCTE {
			continue
		}
		t.Run(spec.name, func(t *testing.T) {
			w, mock := repairPGMock(t)
			expectProcedureMissingForInitialization(mock, "app", spec)
			expectProcedureWritableCTEForInitialization(mock, &pq.Error{Code: "42601", Message: "data-modifying CTE unsupported"})
			mock.ExpectRollback()
			report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", "postgres", spec)
			require.ErrorContains(t, err, "DELETE RETURNING")
			require.ErrorContains(t, err, "data-modifying CTE unsupported")
			require.Empty(t, report.Items[0].Stage)
			require.Equal(t, 1, report.Failed)
			require.Empty(t, report.Items[0].DDL)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

const returningProbePattern = `^DO \$dbgold_move\$.*INSERT INTO pg_temp\..*DELETE FROM .*RETURNING src AS payload.*GET DIAGNOSTICS affected = ROW_COUNT.*\$dbgold_move\$$`

func TestProcedureSelectsVerifiedReturningFallback(t *testing.T) {
	for _, product := range []string{"gaussdb", "vastbase", "gbase", "seabox"} {
		for i, build := range []func(string, string, bool) string{changeDataToHistoryFallbackDDL, changeDataToMainFallbackDDL} {
			spec := compatibilityProcedureSpecs[i]
			t.Run(product+"/"+spec.name, func(t *testing.T) {
				w, m := repairPGMock(t)
				expectProcedureMissingForInitialization(m, "app", spec)
				code := []pq.ErrorCode{"42601", "0A000"}[i]
				expectWorkflowPlan(m, &pq.Error{Code: code, Message: "two DML statements in WITH are unsupported"})
				m.ExpectExec(returningProbePattern).WillReturnResult(sqlmock.NewResult(0, 0))
				expectWorkflowCleanup(m)
				ddl := build("app", "pg_catalog", true)
				expectUUIDSavepoint(m)
				m.ExpectExec(regexp.QuoteMeta(ddl)).WillReturnResult(sqlmock.NewResult(0, 0))
				expectUUIDProbe(m, false)
				m.ExpectCommit()
				report, err := ensurePGProcedureSpecCompatibility(t.Context(), w.db, "app", product, spec)
				require.NoError(t, err)
				require.Equal(t, 1, report.Created)
				require.Equal(t, ddl, report.Items[0].DDL)
				require.NotContains(t, ddl, "WITH moved")
				require.NotContains(t, ddl, "LOCK TABLE")
				require.Contains(t, ddl, "RETURNING src AS payload")
				require.Contains(t, ddl, "IF moved_count<>inserted_count")
				require.NoError(t, m.ExpectationsWereMet())
			})
		}
	}
}

func TestProcedureProbeFailureDoesNotInstallUnverifiedDDL(t *testing.T) {
	for _, stage := range []string{"temp_table", "permission", "canceled", "fallback", "rollback", "release"} {
		t.Run(stage, func(t *testing.T) {
			w, m := repairPGMock(t)
			spec := compatibilityProcedureSpecs[0]
			expectProcedureMissingForInitialization(m, "app", spec)
			cause := &pq.Error{Code: "0A000", Message: "failure at " + stage}
			switch stage {
			case "temp_table":
				m.ExpectExec("SAVEPOINT procedure_capability_probe").WillReturnResult(sqlmock.NewResult(0, 0))
				m.ExpectExec("CREATE TEMP TABLE").WillReturnError(cause)
				expectWorkflowCleanup(m)
			case "permission", "canceled":
				cause.Code = "42501"
				if stage == "canceled" {
					cause.Code = "57014"
				}
				expectProcedureWritableCTEForInitialization(m, cause)
			case "fallback":
				expectWorkflowPlan(m, &pq.Error{Code: "42601", Message: "original CTE rejected"})
				m.ExpectExec(returningProbePattern).WillReturnError(cause)
				expectWorkflowCleanup(m)
			case "rollback":
				expectWorkflowPlan(m, nil)
				m.ExpectExec("ROLLBACK TO SAVEPOINT procedure_capability_probe").WillReturnError(cause)
			case "release":
				expectWorkflowPlan(m, nil)
				m.ExpectExec("ROLLBACK TO SAVEPOINT procedure_capability_probe").WillReturnResult(sqlmock.NewResult(0, 0))
				m.ExpectExec("RELEASE SAVEPOINT procedure_capability_probe").WillReturnError(cause)
			}
			m.ExpectRollback()
			report, err := ensurePGProcedureSpecCompatibility(t.Context(), w.db, "app", "gaussdb", spec)
			require.ErrorIs(t, err, cause)
			if stage == "fallback" {
				require.ErrorContains(t, err, "original CTE rejected")
			}
			require.Equal(t, 1, report.Failed)
			require.Empty(t, report.Items[0].DDL)
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}

func TestProcedureReusesNullInputModes(t *testing.T) {
	w, m := repairPGMock(t)
	spec := compatibilityProcedureSpecs[0]
	expectProcedureHeaderForInitialization(m, "app")
	m.ExpectQuery("SELECT p.oid,p.pronargdefaults,p.provariadic,COALESCE").
		WithArgs("app", spec.name).WillReturnRows(procedureMetadataRows().AddRow(88, 0, 0, nil))
	expectBuiltinNoConflictsForInitialization(m, "app", spec.name, 88)
	expectUUIDSavepoint(m)
	m.ExpectQuery("pg_get_functiondef").WithArgs(int64(88)).
		WillReturnRows(sqlmock.NewRows([]string{"ddl"}).AddRow("original definition"))
	expectUUIDProbe(m, false)
	m.ExpectRollback()
	report, err := ensurePGProcedureSpecCompatibility(t.Context(), w.db, "app", "gaussdb", spec)
	require.NoError(t, err)
	require.Equal(t, 1, report.Reused)
	require.NoError(t, m.ExpectationsWereMet())
}

func TestProcedureMissingProkindFailsOnlyItsOwnItem(t *testing.T) {
	for _, spec := range compatibilityProcedureSpecs {
		t.Run(spec.name, func(t *testing.T) {
			w, mock := repairPGMock(t)
			expectUUIDHeader(mock, "app")
			mock.ExpectQuery(`SELECT EXISTS .*pg_attribute.*attname='prokind'`).
				WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
			mock.ExpectRollback()
			report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", "gaussdb", spec)
			require.ErrorContains(t, err, "prokind")
			require.Equal(t, 1, report.Total)
			require.Equal(t, 1, report.Failed)
			require.Empty(t, report.Items[0].DDL)
			require.Equal(t, "procedure", report.Items[0].Kind)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestProcedureFunctionCollisionIsPreserved(t *testing.T) {
	for _, spec := range compatibilityProcedureSpecs {
		t.Run(spec.name, func(t *testing.T) {
			w, mock := repairPGMock(t)
			expectProcedureHeaderForInitialization(mock, "app")
			mock.ExpectQuery(`SELECT p.oid,p.pronargdefaults,p.provariadic,COALESCE`).
				WithArgs("app", spec.name).WillReturnRows(procedureMetadataRows())
			expectUUIDSavepoint(mock)
			mock.ExpectQuery(regexp.QuoteMeta(`SELECT $1::regprocedure::oid`)).
				WithArgs(qualifiedFunction("app", spec.name) + "(" + spec.identityArguments() + ")").
				WillReturnRows(sqlmock.NewRows([]string{"oid"}).AddRow(123))
			expectUUIDProbe(mock, false)
			mock.ExpectQuery(`SELECT p.oid,p.pronargdefaults,p.provariadic,COALESCE.*p.prokind='p'`).
				WithArgs(int64(123), "app").WillReturnRows(procedureMetadataRows())
			mock.ExpectRollback()
			report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", "postgres", spec)
			require.ErrorContains(t, err, "已保留原定义")
			require.Equal(t, 1, report.Failed)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestProcedureRejectsOutInoutVariadicAndAmbiguousOverloads(t *testing.T) {
	for _, spec := range compatibilityProcedureSpecs {
		t.Run(spec.name, func(t *testing.T) {
			for _, sample := range []struct {
				name, modes string
				variadic    int
				conflict    bool
			}{
				{name: "out", modes: "i,o"},
				{name: "inout", modes: "b"},
				{name: "variadic", modes: "v", variadic: 1043},
				{name: "default_overload", conflict: true},
				{name: "string_literal_overload", conflict: true},
			} {
				t.Run(sample.name, func(t *testing.T) {
					w, mock := repairPGMock(t)
					expectProcedureHeaderForInitialization(mock, "app")
					mock.ExpectQuery(`SELECT p.oid,p.pronargdefaults,p.provariadic,COALESCE`).
						WithArgs("app", spec.name).WillReturnRows(procedureMetadataRows().AddRow(88, 0, sample.variadic, sample.modes))
					mock.ExpectQuery(`SELECT EXISTS .*p.proname=COALESCE`).WithArgs("app", spec.name, int64(88)).
						WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(sample.conflict))
					mock.ExpectRollback()
					report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", "postgres", spec)
					require.ErrorContains(t, err, "已保留原定义")
					require.Equal(t, 1, report.Failed)
					require.NoError(t, mock.ExpectationsWereMet())
				})
			}
		})
	}
}

func TestProcedureReadsActualDefinitionShapesAndWarnsWithoutFabrication(t *testing.T) {
	for _, spec := range compatibilityProcedureSpecs {
		t.Run(spec.name, func(t *testing.T) {
			for _, sample := range []struct {
				name string
				rows *sqlmock.Rows
				err  error
				want string
			}{
				{"scalar", sqlmock.NewRows([]string{"pg_get_functiondef"}).AddRow("ORIGINAL SCALAR"), nil, "ORIGINAL SCALAR"},
				{"vendor_record", sqlmock.NewRows([]string{"name", "headerlines", "definition"}).AddRow("proc", 2, []byte("ORIGINAL VENDOR")), nil, "ORIGINAL VENDOR"},
				{"vendor_uppercase_field", sqlmock.NewRows([]string{"name", "DEFINITION"}).AddRow("proc", "ORIGINAL UPPER"), nil, "ORIGINAL UPPER"},
				{"unreadable", nil, errors.New("definition permission denied"), ""},
				{"no_definition_field", sqlmock.NewRows([]string{"name", "header"}).AddRow("proc", "unknown"), nil, ""},
				{"null_definition", sqlmock.NewRows([]string{"definition"}).AddRow(nil), nil, ""},
				{"empty_definition", sqlmock.NewRows([]string{"definition"}).AddRow(" \n"), nil, ""},
				{"multiple_rows", sqlmock.NewRows([]string{"definition"}).AddRow("first").AddRow("second"), nil, ""},
			} {
				t.Run(sample.name, func(t *testing.T) {
					w, mock := repairPGMock(t)
					expectProcedureHeaderForInitialization(mock, "app")
					mock.ExpectQuery(`SELECT p.oid,p.pronargdefaults,p.provariadic,COALESCE`).
						WithArgs("app", spec.name).WillReturnRows(procedureMetadataRows().AddRow(88, spec.minDefaults, 0, spec.modes))
					expectBuiltinNoConflictsForInitialization(mock, "app", spec.name, 88)
					expectUUIDSavepoint(mock)
					query := mock.ExpectQuery(regexp.QuoteMeta(`SELECT * FROM "pg_catalog".pg_get_functiondef($1::oid)`)).WithArgs(int64(88))
					if sample.err != nil {
						query.WillReturnError(sample.err)
					} else {
						query.WillReturnRows(sample.rows)
					}
					expectUUIDProbe(mock, sample.want == "")
					mock.ExpectRollback()
					report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", "postgres", spec)
					require.NoError(t, err)
					require.Equal(t, 1, report.Reused)
					require.Equal(t, sample.want, report.Items[0].DDL)
					if sample.want == "" {
						require.NotEmpty(t, report.Items[0].DefinitionWarning)
					} else {
						require.Empty(t, report.Items[0].DefinitionWarning)
					}
					require.NoError(t, mock.ExpectationsWereMet())
				})
			}
		})
	}
}

func TestProcedureConcurrentCreationRetriesItsOwnTransaction(t *testing.T) {
	for _, spec := range compatibilityProcedureSpecs {
		t.Run(spec.name, func(t *testing.T) {
			w, mock := repairPGMock(t)
			expectProcedureCreatedForInitialization(mock, "app", "postgres", &pq.Error{Code: "42723", Message: "procedure already exists"}, spec)
			expectProcedureReusedForInitialization(mock, "app", spec)
			report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", "postgres", spec)
			require.NoError(t, err)
			require.Equal(t, 1, report.Reused)
			require.Zero(t, report.Created)
			require.Equal(t, "EXISTING PROCEDURE", report.Items[0].DDL)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func expectProcedureBothHeadersRejected(m sqlmock.Sqlmock, terminalCode string, specs ...compatibilityProcedureSpec) {
	spec := compatibilityProcedureSpecs[0]
	if len(specs) > 0 {
		spec = specs[0]
	}
	expectProcedureMissingForInitialization(m, "app", spec)
	if spec.writableCTE {
		expectProcedureWritableCTEForInitialization(m, nil)
	}
	expectUUIDSavepoint(m)
	m.ExpectExec(regexp.QuoteMeta(spec.ddl("app", "pg_catalog", false))).
		WillReturnError(&pq.Error{Code: "42601", Message: "preferred header rejected"})
	expectUUIDProbe(m, true)
	expectUUIDSavepoint(m)
	m.ExpectExec(regexp.QuoteMeta(spec.ddl("app", "pg_catalog", true))).
		WillReturnError(&pq.Error{Code: pq.ErrorCode(terminalCode), Message: "alternate header rejected"})
	expectUUIDProbe(m, true)
	m.ExpectRollback()
}

func TestProcedureHeaderFailuresRetainBothDiagnosticsAndTerminalClassification(t *testing.T) {
	for _, spec := range compatibilityProcedureSpecs {
		t.Run(spec.name, func(t *testing.T) {
			for _, code := range []string{"42601", "42501"} {
				t.Run(code, func(t *testing.T) {
					w, mock := repairPGMock(t)
					expectProcedureBothHeadersRejected(mock, code, spec)
					report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", "postgres", spec)
					require.ErrorContains(t, err, "preferred header rejected")
					require.ErrorContains(t, err, "alternate header rejected")
					require.Equal(t, code, compatibilitySQLState(err))
					require.Equal(t, 1, report.Failed)
					require.Contains(t, report.Items[0].Error, "preferred header rejected")
					require.Equal(t, "create", report.Items[0].Stage)
					require.Equal(t, code, report.Items[0].DriverError.SQLState)
					require.NoError(t, mock.ExpectationsWereMet())
				})
			}
			t.Run("terminal_creation_race_retries", func(t *testing.T) {
				w, mock := repairPGMock(t)
				expectProcedureBothHeadersRejected(mock, "42723", spec)
				expectProcedureReusedForInitialization(mock, "app", spec)
				report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", "postgres", spec)
				require.NoError(t, err)
				require.Equal(t, 1, report.Reused)
				require.Empty(t, report.Items[0].Stage)
				require.NoError(t, mock.ExpectationsWereMet())
			})
		})
	}
}

func TestProcedureCatalogHelpersUseResolvedCatalog(t *testing.T) {
	for _, spec := range compatibilityProcedureSpecs {
		t.Run(spec.name, func(t *testing.T) {
			w, mock := repairPGMock(t)
			const schema = `target "helpers"`
			mock.ExpectBegin()
			expectUUIDSavepoint(mock)
			mock.ExpectQuery(`SELECT EXISTS .*pg_catalog.pg_proc`).
				WillReturnError(&pq.Error{Code: "42P01", Message: "use vendor catalog"})
			expectUUIDProbe(mock, true)
			expectUUIDSavepoint(mock)
			mock.ExpectQuery(`SELECT EXISTS .*sys_catalog.pg_proc`).
				WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
			expectUUIDProbe(mock, false)
			mock.ExpectExec(regexp.QuoteMeta("SET LOCAL search_path TO " + source.QuotePGIdent(schema) + ", sys_catalog, public")).
				WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(`SELECT EXISTS .*sys_catalog.pg_attribute.*attname='prokind'`).
				WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
			// Both helper calls must bind to the discovered system catalog even with
			// the target schema first in search_path. No user-defined helper is called.
			mock.ExpectQuery(regexp.QuoteMeta(`SELECT p.oid,p.pronargdefaults,p.provariadic,COALESCE("sys_catalog".array_to_string`)).
				WithArgs(schema, spec.name).WillReturnRows(procedureMetadataRows().AddRow(88, spec.minDefaults, 0, spec.modes))
			expectBuiltinNoConflictsForInitialization(mock, schema, spec.name, 88)
			expectUUIDSavepoint(mock)
			mock.ExpectQuery(regexp.QuoteMeta(`SELECT * FROM "sys_catalog".pg_get_functiondef($1::oid)`)).
				WithArgs(int64(88)).WillReturnRows(sqlmock.NewRows([]string{"name", "definition"}).AddRow("proc", "ORIGINAL VENDOR PROCEDURE"))
			expectUUIDProbe(mock, false)
			mock.ExpectRollback()
			report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, schema, "kingbase", spec)
			require.NoError(t, err)
			require.Equal(t, 1, report.Reused)
			require.Equal(t, "ORIGINAL VENDOR PROCEDURE", report.Items[0].DDL)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestCreatePVIRequiresExactDefaultInoutMetadata(t *testing.T) {
	spec := compatibilityProcedureSpecs[2]
	for _, sample := range []struct {
		name, modes string
		defaults    int
		variadic    int64
	}{
		{name: "missing_default", modes: "i,i,i,i,i,i,b"},
		{name: "too_many_defaults", modes: "i,i,i,i,i,i,b", defaults: 2},
		{name: "all_in_implicit", defaults: 1},
		{name: "all_in_explicit", modes: "i,i,i,i,i,i,i", defaults: 1},
		{name: "misplaced_inout", modes: "b,i,i,i,i,i,i", defaults: 1},
		{name: "extra_out", modes: "i,i,i,i,i,i,o,b", defaults: 1},
		{name: "variadic", modes: "i,i,i,i,i,i,v", defaults: 1, variadic: 1043},
	} {
		t.Run(sample.name, func(t *testing.T) {
			w, mock := repairPGMock(t)
			expectProcedureHeaderForInitialization(mock, "app")
			mock.ExpectQuery(`SELECT p.oid,p.pronargdefaults,p.provariadic,COALESCE`).
				WithArgs("app", spec.name).WillReturnRows(procedureMetadataRows().AddRow(88, sample.defaults, sample.variadic, sample.modes))
			expectBuiltinNoConflictsForInitialization(mock, "app", spec.name, 88)
			mock.ExpectRollback()
			report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", "postgres", spec)
			require.ErrorContains(t, err, "已保留原定义")
			require.Equal(t, 1, report.Failed)
			require.Empty(t, report.Items[0].DDL)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestCreatePVIInitializationDoesNotProbeWritableCTE(t *testing.T) {
	w, mock := repairPGMock(t)
	spec := compatibilityProcedureSpecs[2]
	require.False(t, spec.writableCTE)
	expectProcedureCreatedForInitialization(mock, "app", "postgres", nil, spec)
	report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", "postgres", spec)
	require.NoError(t, err)
	require.Equal(t, 1, report.Created)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestMoveProceduresRetainImplicitInModesAndExistingDefaults(t *testing.T) {
	for _, spec := range compatibilityProcedureSpecs[:2] {
		t.Run(spec.name, func(t *testing.T) {
			for _, modes := range []string{"", "i"} {
				for defaults := 0; defaults <= 1; defaults++ {
					w, mock := repairPGMock(t)
					expectProcedureHeaderForInitialization(mock, "app")
					mock.ExpectQuery(`SELECT p.oid,p.pronargdefaults,p.provariadic,COALESCE`).
						WithArgs("app", spec.name).WillReturnRows(procedureMetadataRows().AddRow(88, defaults, 0, modes))
					expectBuiltinNoConflictsForInitialization(mock, "app", spec.name, 88)
					expectUUIDSavepoint(mock)
					mock.ExpectQuery(regexp.QuoteMeta(`SELECT * FROM "pg_catalog".pg_get_functiondef($1::oid)`)).
						WithArgs(int64(88)).WillReturnRows(sqlmock.NewRows([]string{"definition"}).AddRow("EXISTING MOVE PROCEDURE"))
					expectUUIDProbe(mock, false)
					mock.ExpectRollback()
					report, err := ensurePGProcedureSpecCompatibility(context.Background(), w.db, "app", "postgres", spec)
					require.NoError(t, err)
					require.Equal(t, 1, report.Reused)
					require.Equal(t, "EXISTING MOVE PROCEDURE", report.Items[0].DDL)
					require.NoError(t, mock.ExpectationsWereMet())
				}
			}
		})
	}
}
