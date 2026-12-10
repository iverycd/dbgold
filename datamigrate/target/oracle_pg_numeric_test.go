package target

import (
	"testing"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/valueconv"
	"github.com/DATA-DOG/go-sqlmock"
	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/network"
	"github.com/stretchr/testify/require"
)

func TestPGOracleInspectExistingFixedNumbers(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sourceScale  int64
		partitioned  bool
		verifiedPlan bool
		strict       bool
		adopt        bool
		hidden       bool
	}{
		{name: "ordinary target", adopt: true},
		{name: "unproved partitioned target", partitioned: true},
		{name: "verified target partitions", partitioned: true, verifiedPlan: true, adopt: true},
		{name: "known source declaration", sourceScale: 3},
		{name: "strict recovery validation", strict: true},
		{name: "hidden target column", hidden: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, mock := oracleMockWriter(t)
			if tc.verifiedPlan || tc.strict {
				mock.ExpectQuery(`SELECT COUNT\(\*\) FROM ALL_TABLES`).WithArgs("APP", "T").WillReturnRows(sqlmock.NewRows([]string{"COUNT"}).AddRow(1))
			} else {
				partitioned := "NO"
				if tc.partitioned {
					partitioned = "YES"
				}
				mock.ExpectQuery(`SELECT COUNT\(\*\), MAX\(PARTITIONED\) FROM ALL_TABLES`).WithArgs("APP", "T").
					WillReturnRows(sqlmock.NewRows([]string{"COUNT", "PARTITIONED"}).AddRow(1, partitioned))
			}
			oracleFixedNumberColumns(mock, 2)
			if tc.adopt || tc.hidden {
				rows := sqlmock.NewRows([]string{"COLUMN_NAME", "NULLABLE", "DEFAULT_LENGTH", "VIRTUAL_COLUMN"})
				if tc.adopt {
					rows.AddRow("WEIGHT", "N", nil, "NO")
				}
				mock.ExpectQuery("SELECT COLUMN_NAME,NULLABLE,DEFAULT_LENGTH,VIRTUAL_COLUMN").WithArgs("APP", "T").WillReturnRows(rows)
			}
			if tc.adopt {
				mock.ExpectQuery("SELECT OWNER,TRIGGER_NAME FROM ALL_TRIGGERS").WithArgs("APP", "T").
					WillReturnRows(sqlmock.NewRows([]string{"OWNER", "TRIGGER_NAME"}))
			}
			columns := []source.ColumnInfo{{Name: "Weight", DataType: "numeric"}}
			if tc.sourceScale > 0 {
				columns[0].Precision, columns[0].Scale = 20, tc.sourceScale
			}
			if tc.strict {
				require.ErrorContains(t, w.ValidatePGOracleDataTable(t.Context(), "T", columns, nil), "缩小源数值范围")
			} else {
				result, err := w.InspectPGOracleDataTableNumbers(t.Context(), "T", columns, nil, map[string]bool{"Weight": true}, tc.verifiedPlan)
				if tc.adopt {
					require.NoError(t, err)
					require.Equal(t, "WEIGHT", result["Weight"].Name)
					require.EqualValues(t, 26, result["Weight"].Precision)
					require.EqualValues(t, 2, result["Weight"].Scale)
					require.True(t, result["Weight"].ScaleKnown)
					require.Zero(t, columns[0].Precision)
				} else {
					if tc.hidden {
						require.ErrorContains(t, err, "缺少可显式写入的列定义")
					} else {
						require.ErrorContains(t, err, "缩小源数值范围")
					}
					require.Empty(t, result)
				}
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPGOracleCopyExistingFixedNumbersRechecksEachBatch(t *testing.T) {
	w, mock := oracleMockWriter(t)
	w.ConfigurePGOracle(map[string][]source.ColumnInfo{"T": {{Name: "WEIGHT", DataType: "numeric"}}})
	columns, types := []string{"WEIGHT"}, []string{"NUMERIC"}
	frozen := []valueconv.OracleColumn{{Name: "WEIGHT", DataType: "NUMBER", Precision: 26, Scale: 2, ScaleKnown: true}}

	oracleFixedNumberColumns(mock, 2)
	mock.ExpectBegin()
	oracleFixedNumberBatch(mock, 2, "NO", "NO")
	mock.ExpectPrepare("INSERT INTO").ExpectExec().WithArgs(oracleArrayMatch{n: 1, check: func(a []any) bool {
		num, ok := a[0].(*goora.Number)
		if !ok {
			return false
		}
		s, err := num.String()
		return err == nil && s == "-1.25"
	}}).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, w.CopyPGOracleDataWithNumbers(t.Context(), "T", columns, types, [][]any{{"-1.25"}}, frozen, false))

	// A changed catalog must be observed despite the first batch having
	// cached target metadata. Neither a narrowed nor a virtual column is writable.
	mock.ExpectBegin()
	oracleFixedNumberBatch(mock, 1, "NO", "NO")
	mock.ExpectRollback()
	require.ErrorContains(t, w.CopyPGOracleDataWithNumbers(t.Context(), "T", columns, types, [][]any{{"1.25"}}, frozen, false), "在预检后变化")
	mock.ExpectBegin()
	oracleFixedNumberBatch(mock, 2, "YES", "NO")
	mock.ExpectRollback()
	require.ErrorContains(t, w.CopyPGOracleDataWithNumbers(t.Context(), "T", columns, types, [][]any{{"1.25"}}, frozen, false), "可写性在预检后变化")
	mock.ExpectBegin()
	oracleFixedNumberBatch(mock, 2, "NO", "YES")
	mock.ExpectRollback()
	require.ErrorContains(t, w.CopyPGOracleDataWithNumbers(t.Context(), "T", columns, types, [][]any{{"1.25"}}, frozen, false), "分区状态在预检后变化")

	// Revalidate the real source value when it differs from the preflight scan.
	mock.ExpectBegin()
	oracleFixedNumberBatch(mock, 2, "NO", "NO")
	mock.ExpectPrepare("INSERT INTO")
	mock.ExpectRollback()
	require.ErrorContains(t, w.CopyPGOracleDataWithNumbers(t.Context(), "T", columns, types, [][]any{{"1.234"}}, frozen, false), "拒绝舍入或截断")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPGOracleCopyExistingFixedNumberDefersTargetNullConstraint(t *testing.T) {
	w, mock := oracleMockWriter(t)
	w.ConfigurePGOracle(map[string][]source.ColumnInfo{"T": {{Name: "WEIGHT", DataType: "numeric", IsNullable: true}}})
	frozen := []valueconv.OracleColumn{{Name: "WEIGHT", DataType: "NUMBER", Precision: 26, Scale: 2, ScaleKnown: true}}
	oracleFixedNumberColumns(mock, 2)
	mock.ExpectBegin()
	oracleFixedNumberBatch(mock, 2, "NO", "NO")
	dbErr := &network.OracleError{ErrCode: 1400}
	mock.ExpectPrepare("INSERT INTO").ExpectExec().WithArgs(oracleArrayMatch{n: 1, check: func(a []any) bool {
		return oracleBoundNull(a[0])
	}}).WillReturnError(dbErr)
	mock.ExpectRollback()
	ctx := WithDeferredConstraintChecks(t.Context())
	require.ErrorIs(t, w.CopyPGOracleDataWithNumbers(ctx, "T", []string{"WEIGHT"}, []string{"NUMERIC"}, [][]any{{nil}}, frozen, false), dbErr)
	require.NoError(t, mock.ExpectationsWereMet())
}

func oracleFixedNumberColumns(mock sqlmock.Sqlmock, scale int) {
	mock.ExpectQuery("SELECT COLUMN_NAME, DATA_TYPE").WithArgs("APP", "T").WillReturnRows(
		sqlmock.NewRows([]string{"COLUMN_NAME", "DATA_TYPE", "NULLABLE", "DATA_PRECISION", "DATA_SCALE", "DATA_LENGTH", "CHAR_LENGTH", "CHAR_USED"}).
			AddRow("WEIGHT", "NUMBER", "N", 26, scale, 22, nil, nil))
}

func oracleFixedNumberBatch(mock sqlmock.Sqlmock, scale int, virtual, partitioned string) {
	mock.ExpectQuery("SELECT c.COLUMN_NAME,c.DATA_TYPE,c.NULLABLE,c.DATA_PRECISION,c.DATA_SCALE,c.VIRTUAL_COLUMN,c.HIDDEN_COLUMN,t.PARTITIONED").
		WithArgs("APP", "T", "WEIGHT").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "DATA_TYPE", "NULLABLE", "DATA_PRECISION", "DATA_SCALE", "VIRTUAL_COLUMN", "HIDDEN_COLUMN", "PARTITIONED"}).
			AddRow("WEIGHT", "NUMBER", "N", 26, scale, virtual, "NO", partitioned))
}
