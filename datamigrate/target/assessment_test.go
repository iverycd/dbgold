package target

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestAssessmentSelectedColumnsSkipSpatialChecks(t *testing.T) {
	db, mock := spatialMock(t)
	mock.ExpectQuery("SELECT column_name,CASE WHEN data_type=").WithArgs("App", "Shapes").
		WillReturnRows(sqlmock.NewRows([]string{"name", "type", "length", "precision", "scale", "nullable", "default", "extra", "ordinal", "time_precision", "generated"}).
			AddRow("Shape", "geometry", 0, 0, 0, "YES", nil, "", 1, 0, ""))
	mock.ExpectQuery(regexp.QuoteMeta(pgSpatialColumnSQL)).WithArgs("App", "Shapes", "Shape").
		WillReturnRows(sqlmock.NewRows([]string{"schema", "type", "typmod"}).AddRow("gis", "geometry", -1))
	// No pg_constraint query is expected when only selected tables are loaded.
	columns, err := AssessmentColumns(WithDeferredConstraintChecks(t.Context()), &PostgresWriter{db: db, schema: "App"}, "Shapes")
	require.NoError(t, err)
	require.Len(t, columns, 1)
	require.Equal(t, "geometry", columns[0].DataType)
}

func TestAssessmentTableExistsOnlyChecksCatalog(t *testing.T) {
	db, mock := spatialMock(t)
	w := &PostgresWriter{db: db, schema: "App"}
	for _, count := range []int{1, 0} {
		mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM pg_class").WithArgs("App", `Ord"ers`).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(count))
		exists, err := AssessmentTableExists(t.Context(), w, `Ord"ers`)
		require.NoError(t, err)
		require.Equal(t, count == 1, exists)
	}
}

func TestAssessmentDamengExistingTablesOnlyChecksSelectedNames(t *testing.T) {
	db, mock := spatialMock(t)
	w := &DaMengWriter{db: db, schema: "APP"}
	const unusual = `ORD'ER"?,_%`
	mock.ExpectQuery("^"+regexp.QuoteMeta("SELECT OBJECT_NAME FROM ALL_OBJECTS WHERE OWNER=? AND OBJECT_TYPE='TABLE' AND OBJECT_NAME IN (?,?,?)")+"$").
		WithArgs("APP", "ORDERS", unusual, "MISSING").
		WillReturnRows(sqlmock.NewRows([]string{"OBJECT_NAME"}).AddRow(unusual).AddRow("ORDERS")).RowsWillBeClosed()
	existing, err := w.AssessmentExistingTables(t.Context(), []string{"ORDERS", unusual, "MISSING"})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"ORDERS": true, unusual: true}, existing)
}

func TestAssessmentDamengExistingTablesEmptyOrCancelled(t *testing.T) {
	db, _ := spatialMock(t)
	w := &DaMengWriter{db: db}
	existing, err := w.AssessmentExistingTables(t.Context(), nil)
	require.NoError(t, err)
	require.Empty(t, existing)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	existing, err = w.AssessmentExistingTables(ctx, []string{"ORDERS"})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, existing)
}

func TestAssessmentDamengExistingTablesDiscardsPartialResults(t *testing.T) {
	db, mock := spatialMock(t)
	w := &DaMengWriter{db: db, schema: "APP"}
	query := regexp.QuoteMeta("SELECT OBJECT_NAME FROM ALL_OBJECTS WHERE OWNER=? AND OBJECT_TYPE='TABLE' AND OBJECT_NAME IN (?,?)")
	catalogErr := errors.New("catalog unavailable")
	tables := []string{"A", "B"}
	mock.ExpectQuery(query).WithArgs("APP", "A", "B").WillReturnError(catalogErr)
	existing, err := w.AssessmentExistingTables(t.Context(), tables)
	require.ErrorIs(t, err, catalogErr)
	require.Nil(t, existing)

	mock.ExpectQuery(query).WithArgs("APP", "A", "B").
		WillReturnRows(sqlmock.NewRows([]string{"OBJECT_NAME"}).AddRow("A").AddRow("B").RowError(1, catalogErr)).RowsWillBeClosed()
	existing, err = w.AssessmentExistingTables(t.Context(), tables)
	require.ErrorIs(t, err, catalogErr)
	require.Nil(t, existing)
}

func TestAssessmentColumnsPreserveDeclaredUnits(t *testing.T) {
	db, mock := spatialMock(t)
	for _, w := range []Writer{&DaMengWriter{db: db, schema: "APP"}, &OracleWriter{db: db, schema: "APP"}} {
		mock.ExpectQuery("SELECT c.COLUMN_NAME,c.DATA_TYPE,.*c.CHAR_USED,c.DATA_LENGTH FROM ALL_TAB_COLUMNS").WithArgs("APP", "Docs").
			WillReturnRows(sqlmock.NewRows([]string{"name", "type", "length", "precision", "scale", "nullable", "default", "extra", "ordinal", "time_precision", "generated", "char_used", "data_length"}).
				AddRow("title", "VARCHAR2", 64, 0, 0, "YES", nil, "", 1, 0, "", "C", 256).
				AddRow("body", "VARCHAR2", 128, 0, 0, "NO", nil, "", 2, 0, "", "B", 128).
				AddRow("amount", "NUMBER", 22, 8, 3, "NO", nil, "", 3, 3, "", nil, 22)).RowsWillBeClosed()
		cols, err := AssessmentColumns(t.Context(), w, "Docs")
		require.NoError(t, err)
		require.Len(t, cols, 3)
		require.Equal(t, "C", cols[0].CharUsed)
		require.EqualValues(t, 64, cols[0].Length)
		require.EqualValues(t, 256, cols[0].DataLength)
		require.Equal(t, "B", cols[1].CharUsed)
		require.Empty(t, cols[2].CharUsed)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}
