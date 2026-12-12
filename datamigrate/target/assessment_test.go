package target

import (
	"dbgold/datamigrate/dialect"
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

func TestAssessmentTableOnlyChecksCatalogAndPresence(t *testing.T) {
	db, mock := spatialMock(t)
	mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM pg_class").WithArgs("App", `Ord"ers`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT 1 FROM "App"."Ord""ers" LIMIT 1`)).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(1))
	exists, nonempty, err := AssessmentTable(t.Context(), &PostgresWriter{db: db, schema: "App", dia: dialect.NewPostgres("postgres")}, `Ord"ers`)
	require.NoError(t, err)
	require.True(t, exists && nonempty)
}
