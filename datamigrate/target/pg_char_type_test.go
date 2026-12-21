package target

import (
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestPGCharTypeProbesOnlyGeneratedDeclarations(t *testing.T) {
	db, mock := partitionInspectorDB(t)
	for _, w := range []PGCharTypeChecker{
		&PostgresWriter{db: db, dbType: "postgres"}, &PostgresWriter{db: db, dbType: "seabox"},
		&HighGoWriter{db: db}, &GaussDBWriter{db: db}, &KingbaseWriter{db: db},
		&GBaseWriter{PostgresWriter: &PostgresWriter{db: db}}, &VastbaseWriter{PostgresWriter: &PostgresWriter{db: db}},
	} {
		mock.ExpectQuery(regexp.QuoteMeta("SELECT CAST(NULL AS varchar(8))")).
			WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(nil))
		require.NoError(t, w.CheckPGCharType(t.Context(), "varchar(8)"))
		rejection := errors.New("length out of range")
		mock.ExpectQuery(regexp.QuoteMeta("SELECT CAST(NULL AS char(20000))")).WillReturnError(rejection)
		require.ErrorIs(t, w.CheckPGCharType(t.Context(), "char(20000)"), rejection)
		for _, invalid := range []string{"", "char(0)", "text", "varchar(5 char)", "varchar(5)) --"} {
			require.ErrorContains(t, w.CheckPGCharType(t.Context(), invalid), "无效")
		}
	}
}
