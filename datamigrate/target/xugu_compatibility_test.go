package target

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/dialect"
	xg "gitee.com/XuguDB/go-xugu-driver"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestXuguCompatibilityCatalogContract(t *testing.T) {
	const schema = `MiXeD"I`
	functions := xuguCompatibilityFunctions(schema)
	procedures := append(xuguBaseProcedures(schema), xuguDemoProcedures(schema)...)
	procedures = append(procedures, xuguDemo2Procedures(schema)...)
	names := allCompatibilityRoutineNames()
	for _, group := range []struct {
		specs []xuguRoutineSpec
		names []string
		kind  string
	}{
		{functions, names.Functions, "function"},
		{procedures, names.Procedures, "procedure"},
	} {
		var actual []string
		for _, s := range group.specs {
			require.Equal(t, group.kind, s.kind, s.name)
			require.NotEmpty(t, s.signature, s.name)
			require.Contains(t, s.ddl, dialect.NewXugu().QualifyTable(schema, s.name))
			require.NotContains(t, s.ddl, "OR REPLACE")
			_, ok := xuguReadRoutineSignature(s.ddl)
			require.True(t, ok, s.name)
			actual = append(actual, s.sourceName)
		}
		require.ElementsMatch(t, group.names, actual)
	}
}

func TestXuguCompatibilityExistingSignature(t *testing.T) {
	proc := `CREATE PROCEDURE "Is"."p"(p_input VARCHAR, p_result IN OUT SYS_REFCURSOR DEFAULT NULL)
AUTHID CURRENT_USER AS BEGIN NULL; END;`
	for _, test := range []struct {
		ddl string
		ok  bool
	}{
		{`CREATE OR REPLACE PROCEDURE "Is"."p" (p_input IN VARCHAR2, IN OUT p_result SYS_REFCURSOR := NULL) IS BEGIN NULL; END;`, true},
		{strings.ReplaceAll(proc, "SYS_REFCURSOR", "VARCHAR"), false},
		{strings.ReplaceAll(proc, "IN OUT", "OUT"), false},
		{strings.ReplaceAll(proc, " DEFAULT NULL", ""), false},
		{strings.ReplaceAll(proc, " DEFAULT NULL", " DEFAULT 1"), false},
		{strings.ReplaceAll(proc, "p_input", "other"), false},
		{strings.ReplaceAll(proc, "p_input VARCHAR", "p_input VARCHAR(8)"), false},
		{`CREATE FUNCTION "Is"."p"(p_input VARCHAR) RETURN VARCHAR IS BEGIN RETURN 'x'; END;`, false},
	} {
		require.Equal(t, test.ok, xuguRoutineSignaturesMatch(proc, test.ddl), test.ddl)
	}
}

func TestXuguCompatibilityReservedRelationNames(t *testing.T) {
	for _, test := range []struct {
		name      string
		relation  string
		sensitive bool
		conflict  bool
	}{
		{"exact", "get_uuid", true, true},
		{"case folded", "Get_UUID", false, true},
		{"distinct spelling", "Get_UUID", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			w, mock := newXuguRebuildMock(t)
			mock.ExpectQuery("SHOW cata_case_sensitive").
				WillReturnRows(sqlmock.NewRows([]string{"sensitive"}).AddRow(test.sensitive))
			columns := []string{"schema", "name", "ret", "valid", "system", "pipelined", "definition"}
			mock.ExpectQuery(xuguRoutineCatalogSQL).WithArgs(w.schema, "get_uuid").
				WillReturnRows(sqlmock.NewRows(columns))
			if !test.conflict {
				spec := xuguCompatibilityFunctions(w.schema)[0]
				require.Equal(t, "get_uuid", spec.name)
				mock.ExpectExec(spec.ddl).WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectQuery(xuguRoutineCatalogSQL).WithArgs(w.schema, "get_uuid").
					WillReturnRows(sqlmock.NewRows(columns).AddRow(w.schema, spec.name, "VARCHAR", true, false, false, spec.ddl))
			}
			report, err := EnsureCompatibilityFunctions(t.Context(), w, CompatibilityRoutineNames{
				Functions:         []string{"get_uuid"},
				ReservedRelations: []string{test.relation},
			})
			require.Empty(t, report.Items[0].Stage)
			if test.conflict {
				require.ErrorContains(t, err, "目标名称与本次选择的表或视图")
				require.Equal(t, 1, report.Failed)
				require.Zero(t, report.Created)
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, report.Created)
			}
		})
	}
}

func TestXuguRoutineCreationFailureStage(t *testing.T) {
	for _, scenario := range []string{"existing_invalid", "create_failed", "created_invalid", "read_failed", "race_reused", "race_read_failed"} {
		t.Run(scenario, func(t *testing.T) {
			w, mock := newXuguRebuildMock(t)
			spec := xuguCompatibilityFunctions(w.schema)[0]
			mock.ExpectQuery("SHOW cata_case_sensitive").WillReturnRows(sqlmock.NewRows([]string{"sensitive"}).AddRow(false))
			columns := []string{"schema", "name", "ret", "valid", "system", "pipelined", "definition"}
			lookup := func() *sqlmock.ExpectedQuery {
				return mock.ExpectQuery(xuguRoutineCatalogSQL).WithArgs(w.schema, spec.name)
			}
			existing := func(valid bool) *sqlmock.Rows {
				return sqlmock.NewRows(columns).AddRow(w.schema, spec.name, "VARCHAR", valid, false, false, spec.ddl)
			}
			if scenario == "existing_invalid" {
				lookup().WillReturnRows(existing(false))
			} else {
				lookup().WillReturnRows(sqlmock.NewRows(columns))
				create := mock.ExpectExec(spec.ddl)
				switch scenario {
				case "create_failed":
					create.WillReturnError(&xg.ServerError{Code: "E5021", Message: "DDL rejected"})
				case "race_reused", "race_read_failed":
					create.WillReturnError(&xg.ServerError{Code: "E9016", Message: "already exists"})
					if scenario == "race_reused" {
						lookup().WillReturnRows(existing(true))
					} else {
						lookup().WillReturnError(errors.New("catalog unavailable"))
					}
				default:
					create.WillReturnResult(sqlmock.NewResult(0, 0))
					if scenario == "created_invalid" {
						lookup().WillReturnRows(existing(false))
					} else {
						lookup().WillReturnError(errors.New("catalog unavailable"))
					}
				}
			}
			report, err := EnsureCompatibilityFunctions(t.Context(), w, CompatibilityRoutineNames{Functions: []string{spec.name}})
			require.Len(t, report.Items, 1)
			item := report.Items[0]
			require.Equal(t, map[string]string{"create_failed": "create", "created_invalid": "compile"}[scenario], item.Stage)
			if scenario == "race_reused" {
				require.NoError(t, err)
				require.Equal(t, "reused", item.Status)
			} else {
				require.Error(t, err)
				require.Equal(t, "failed", item.Status)
			}
			if scenario == "create_failed" {
				require.Equal(t, "E5021", item.DriverError.Code)
				require.Contains(t, item.Error, "DDL rejected")
			}
		})
	}
}

func newXuguRoutineIntegrationWriter(t *testing.T, ctx context.Context) *XuguWriter {
	t.Helper()
	dsn := os.Getenv("MYSQL_XUGU_TEST_TARGET_DSN")
	if dsn == "" {
		t.Skip("requires MYSQL_XUGU_TEST_TARGET_DSN with CREATE SCHEMA privilege")
	}
	root, err := NewXuguWriter(dsn, "", ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	schema := fmt.Sprintf("XgRoutine%d", time.Now().UnixNano())
	q := dialect.NewXugu().QuoteIdent(schema)
	businessExec(t, ctx, root.db, "CREATE SCHEMA "+q)
	t.Cleanup(func() { businessExec(t, context.Background(), root.db, "DROP SCHEMA "+q+" CASCADE") })
	writer, err := NewXuguWriter(dsn, schema, ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	return writer
}

func TestXuguCompatibilityCatalogSQLIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	w := newXuguRoutineIntegrationWriter(t, ctx)
	names := allCompatibilityRoutineNames()
	names.Functions = append(names.Functions, "GET_UUID", "unlisted", "table_category_add")
	names.Procedures = append(names.Procedures, "UNLISTED", "get_uuid", "GETQINGDANRCJGL")
	first, err := EnsureCompatibilityFunctions(ctx, w, names)
	require.NoError(t, err)
	require.Equal(t, 62, first.Created)
	require.Equal(t, 62, first.Total)
	for _, item := range first.Items {
		require.Equal(t, w.schema, item.Schema)
		require.NotEmpty(t, item.DDL)
	}
	second, err := EnsureCompatibilityFunctions(ctx, w, names)
	require.NoError(t, err)
	require.Equal(t, 62, second.Reused)
	require.Zero(t, second.Created)
}

func TestXuguCompatibilityConflictSQLIntegration(t *testing.T) {
	w := newXuguRoutineIntegrationWriter(t, t.Context())
	ctx := t.Context()
	name := dialect.NewXugu().QualifyTable(w.schema, "get_uuid")
	businessExec(t, ctx, w.db, "CREATE FUNCTION "+name+"() RETURN INTEGER AS BEGIN RETURN 76; END;")
	report, err := EnsureCompatibilityFunctions(ctx, w, CompatibilityRoutineNames{
		Functions:  []string{"Get_UUID", "get_uuid", "NEWID", "unlisted"},
		Procedures: []string{"Abs_Date_Diff"},
	})
	require.ErrorContains(t, err, "get_uuid")
	require.Equal(t, 3, report.Total)
	require.Equal(t, 2, report.Created)
	require.Equal(t, 1, report.Failed)
	var got int
	require.NoError(t, w.db.QueryRowContext(ctx, "SELECT "+name+"() FROM DUAL").Scan(&got))
	require.Equal(t, 76, got)
}

func TestXuguCompatibilityRelationDriverErrorSQLIntegration(t *testing.T) {
	w := newXuguRoutineIntegrationWriter(t, t.Context())
	name := w.Dialect().QualifyTable(w.schema, "get_uuid")
	businessExec(t, t.Context(), w.db, "CREATE TABLE "+name+" (id INT)")
	businessExec(t, t.Context(), w.db, "INSERT INTO "+name+" VALUES (76)")
	report, err := EnsureCompatibilityFunctions(t.Context(), w, CompatibilityRoutineNames{
		Functions:  []string{"get_uuid"},
		Procedures: []string{"abs_date_diff"},
	})
	require.Error(t, err)
	require.Equal(t, 1, report.Failed)
	require.Equal(t, 1, report.Created)
	require.Equal(t, "get_uuid", report.Items[0].Name)
	require.NotNil(t, report.Items[0].DriverError)
	require.NotEmpty(t, report.Items[0].DriverError.Code)
	require.Contains(t, report.Items[0].Error, report.Items[0].DriverError.Message)
	var got int
	require.NoError(t, w.db.QueryRowContext(t.Context(), "SELECT id FROM "+name).Scan(&got))
	require.Equal(t, 76, got)
}

func TestXuguCompatibilityConcurrentSQLIntegration(t *testing.T) {
	w := newXuguRoutineIntegrationWriter(t, t.Context())
	names := CompatibilityRoutineNames{Functions: []string{"get_uuid"}}
	type result struct {
		report *CompatibilityFunctionsReport
		err    error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			report, err := EnsureCompatibilityFunctions(t.Context(), w, names)
			results <- result{report, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.Equal(t, 1, first.report.Created+second.report.Created)
	require.Equal(t, 1, first.report.Reused+second.report.Reused)

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	report, err := EnsureCompatibilityFunctions(cancelled, w, CompatibilityRoutineNames{Functions: []string{"newid"}})
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, report.Total)
}
