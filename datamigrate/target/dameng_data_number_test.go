package target

import (
	"context"
	"regexp"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func damengDataNumberRows(scale, generated int64) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"name", "type", "precision", "scale", "identity", "generated"}).
		AddRow("WEIGHT", "DECIMAL", 20, scale, 0, generated)
}

func TestDamengDataNumberPlanChecksPhysicalTarget(t *testing.T) {
	for _, src := range []string{"oracle", "oscar"} {
		for _, tc := range []struct {
			name                   string
			partitioned, generated int64
			partitionVerified      bool
			wantError              string
		}{
			{name: "ordinary target"},
			{name: "verified partitioned target", partitioned: 1, partitionVerified: true},
			{name: "unverified partitioned target", partitioned: 1, wantError: "分区状态"},
			{name: "generated target", generated: 1, wantError: "可写性"},
		} {
			t.Run(src+"/"+tc.name, func(t *testing.T) {
				w, mock := mockDM(t)
				mock.ExpectQuery(regexp.QuoteMeta(damengExistingColumnsSQL)).WithArgs("APP", "T").
					WillReturnRows(oracleDMExistingRows().AddRow("WEIGHT", "NUMBER", 0, 22, 20, 6, "Y", "B", 0))
				mock.ExpectQuery(regexp.QuoteMeta(damengDataNumberPartitionsSQL)).WithArgs("APP", "T").
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(tc.partitioned))
				if tc.partitioned == 0 || tc.partitionVerified {
					query := damengDataNumberColumnsSQL + "?)"
					if tc.partitioned != 0 {
						query += damengDataNumberNonRoutingSQL
					}
					mock.ExpectQuery(regexp.QuoteMeta(query)).WithArgs("APP", "T", "WEIGHT").
						WillReturnRows(damengDataNumberRows(6, tc.generated))
				}
				info := &source.TableDDLInfo{TableName: "t", Columns: []source.ColumnInfo{{Name: "WEIGHT", DataType: "NUMERIC"}}}
				candidates := map[string]bool{"WEIGHT": true}
				var got map[string]DamengDataNumber
				var err error
				if src == "oracle" {
					got, err = w.PlanOracleDamengDataNumbers(t.Context(), info, dialect.TypeOpt{}, candidates, tc.partitionVerified)
				} else {
					got, err = w.PlanOscarDamengDataNumbers(t.Context(), info, candidates, tc.partitionVerified)
				}
				if tc.wantError == "" {
					require.NoError(t, err)
					require.Equal(t, map[string]DamengDataNumber{"WEIGHT": {Precision: 20, Scale: 6, partitionVerified: tc.partitionVerified}}, got)
				} else {
					require.ErrorContains(t, err, tc.wantError)
					require.Empty(t, got)
				}
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	}
}

func TestDamengDataNumberBatchRejectsValueBeforeWriting(t *testing.T) {
	w, mock := mockDM(t)
	w.SetSourceType("oracle")
	w.ConfigureDamengDataNumbers(map[string]map[string]DamengDataNumber{"T": {"WEIGHT": {Precision: 20, Scale: 6}}})
	err := w.CopyData(context.Background(), "T", []string{"WEIGHT"}, []string{"NUMBER"}, [][]any{{"12.340000"}, {"1.2345678"}})
	require.ErrorContains(t, err, "T.WEIGHT 第 2 行")
	require.ErrorContains(t, err, "NUMBER(20,6)")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestDamengDataNumberBatchKeepsExactBinding(t *testing.T) {
	for _, src := range []string{"oracle", "oscar"} {
		t.Run(src, func(t *testing.T) {
			w, mock := oracleDamengBindingWriter(t)
			w.SetSourceType(src)
			w.ConfigureDamengDataNumbers(map[string]map[string]DamengDataNumber{"T": {"WEIGHT": {Precision: 20, Scale: 6}}})
			mock.ExpectBegin()
			mock.ExpectQuery(regexp.QuoteMeta(damengDataNumberPartitionsSQL)).WithArgs("APP", "T").
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			mock.ExpectQuery(regexp.QuoteMeta(damengDataNumberColumnsSQL+"?)")).WithArgs("APP", "T", "WEIGHT").
				WillReturnRows(damengDataNumberRows(6, 0))
			const insert = `INSERT /*+ MY_STRICT_TABLES(7) */ INTO "APP"."T" ("WEIGHT") VALUES (?)`
			mock.ExpectPrepare(regexp.QuoteMeta(insert)).ExpectExec().WithArgs(oracleDamengDecimalArgument("-1.234567")).
				WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()
			require.NoError(t, w.CopyData(t.Context(), "T", []string{"WEIGHT"}, []string{"NUMERIC"}, [][]any{{"-1.23456700"}}))
		})
	}
}

func TestDamengDataNumberBatchRejectsTargetDrift(t *testing.T) {
	w, mock := mockDM(t)
	w.SetSourceType("oscar")
	w.identCache["T"] = false
	w.ConfigureDamengDataNumbers(map[string]map[string]DamengDataNumber{"T": {"WEIGHT": {Precision: 20, Scale: 6}}})
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(damengDataNumberPartitionsSQL)).WithArgs("APP", "T").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(regexp.QuoteMeta(damengDataNumberColumnsSQL+"?)")).WithArgs("APP", "T", "WEIGHT").
		WillReturnRows(damengDataNumberRows(5, 0))
	mock.ExpectRollback()
	err := w.CopyData(context.Background(), "T", []string{"WEIGHT"}, []string{"NUMERIC"}, [][]any{{"1.123456"}})
	require.ErrorContains(t, err, "T.WEIGHT 的类型或可写性")
	require.NoError(t, mock.ExpectationsWereMet())
}
