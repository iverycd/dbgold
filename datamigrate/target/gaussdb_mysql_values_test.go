package target

import (
	"regexp"
	"testing"

	"dbgold/datamigrate/valueconv"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestGaussMySQLEmptyTextBeforeCopy(t *testing.T) {
	for _, tc := range []struct {
		name, src      string
		value          any
		probe, blocked bool
	}{
		{"empty A", "mysql", "", true, true},
		{"empty compatible", "mysql", "", true, false},
		{"NULL", "mysql", nil, false, false},
		{"space", "mysql", " ", false, false},
		{"other source", "oracle", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, m, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			w := &GaussDBWriter{db: db, schema: "App", srcType: tc.src, valueConv: valueconv.NewPostgres()}
			m.ExpectBegin()
			if tc.probe {
				m.ExpectQuery(regexp.QuoteMeta("SELECT CAST('' AS VARCHAR(1)) IS NULL")).WillReturnRows(sqlmock.NewRows([]string{"coerces"}).AddRow(tc.blocked))
			}
			if tc.blocked {
				m.ExpectRollback()
			} else {
				stmt := m.ExpectPrepare(regexp.QuoteMeta(`COPY "App"."Notes" ("Text") FROM STDIN`))
				stmt.ExpectExec().WithArgs(tc.value).WillReturnResult(sqlmock.NewResult(0, 1))
				stmt.ExpectExec().WithArgs().WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectCommit()
			}
			err = w.CopyData(t.Context(), "Notes", []string{"Text"}, []string{"VARCHAR"}, [][]any{{tc.value}})
			if tc.blocked {
				require.ErrorContains(t, err, "Notes 列 Text")
				require.ErrorContains(t, err, "NULL")
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
	require.Empty(t, firstEmptyMySQLText([]string{"Bin"}, []string{"BLOB"}, [][]any{{[]byte{}}}))
}
func TestMySQLDamengSnapshotRejectsDurations(t *testing.T) {
	w := &DaMengWriter{srcType: "mysql", valueConv: valueconv.NewDaMeng()}
	_, err := w.mysqlInsertRow("T", []string{"Duration"}, []string{"TIME"}, []any{"-12:00:00"})
	require.ErrorContains(t, err, "T.Duration")
}
