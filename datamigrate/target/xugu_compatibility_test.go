package target

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/dialect"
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
