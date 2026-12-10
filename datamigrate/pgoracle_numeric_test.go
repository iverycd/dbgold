package datamigrate

import (
	"context"
	"slices"
	"testing"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/valueconv"
	"github.com/stretchr/testify/require"
)

type pgOracleFixedNumberReaderFixture struct {
	*pgOracleFixtureReader
	numberScans [][]string
}

func (r *pgOracleFixedNumberReaderFixture) StreamPGMySQLNumericRows(_ context.Context, table string, names []string, batch int, consume func([]string, []string, [][]any) error) error {
	r.numberScans = append(r.numberScans, append([]string{table}, names...))
	for page := range slices.Chunk(r.rows[table], batch) {
		if err := consume(names, []string{"NUMERIC"}, page); err != nil {
			return err
		}
	}
	return nil
}

type pgOracleFixedNumberWriterFixture struct {
	*pgOracleFixtureWriter
	fixedCopies []valueconv.OracleColumn
}

func (w *pgOracleFixedNumberWriterFixture) InspectPGOracleDataTableNumbers(ctx context.Context, table string, cols []source.ColumnInfo, allowed map[string]string, candidates map[string]bool, _ bool) (map[string]valueconv.OracleColumn, error) {
	if err := w.ValidatePGOracleDataTable(ctx, table, cols, allowed); err != nil {
		return nil, err
	}
	if table == "WEIGHTS" && candidates["Id"] {
		return map[string]valueconv.OracleColumn{"Id": {Name: "ID", DataType: "NUMBER", Precision: 26, Scale: 2, ScaleKnown: true}}, nil
	}
	return nil, nil
}

func (w *pgOracleFixedNumberWriterFixture) CopyPGOracleDataWithNumbers(ctx context.Context, table string, cols, types []string, rows [][]any, numbers []valueconv.OracleColumn, _ bool) error {
	w.fixedCopies = append(w.fixedCopies, numbers...)
	return w.CopyData(ctx, table, cols, types, rows)
}

func TestPGOracleDataOnlyUsesExistingFixedNumber(t *testing.T) {
	for _, test := range []struct {
		name string
		last any
		fail string
	}{
		{name: "exact fractional values", last: "1.2300"},
		{name: "late fractional loss", last: "1.234", fail: "拒绝舍入或截断"},
		{name: "late overflow", last: "1e24", fail: "拒绝舍入或截断"},
		{name: "late nonfinite value", last: "NaN", fail: "非有限或非法"},
		{name: "late inexact driver representation", last: float64(1.23), fail: "需要精确十进制源值"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, w, _ := pgOracleFixture("Weights", "Ready")
			r.snapshot.Tables[0].Info.Columns[0].DataType = "numeric"
			r.rows["Weights"] = [][]any{{[]byte("-1.25")}, {test.last}}
			w.counts["WEIGHTS"] = 7
			reader := &pgOracleFixedNumberReaderFixture{pgOracleFixtureReader: r}
			writer := &pgOracleFixedNumberWriterFixture{pgOracleFixtureWriter: w}
			m := NewMigrator(reader, writer, &Job{LogCh: make(chan string, 128)}, Config{
				Mode: "include", Filter: "Weights,Ready", Content: "data_only", TargetDBType: "oracle", PageSize: 1,
			})
			preview := m.PreflightPGOracle(t.Context())
			require.True(t, preview.Ready)
			require.Equal(t, "structure", preview.CheckScope)
			require.Zero(t, preview.RowsChecked)
			require.Empty(t, reader.numberScans)
			require.Empty(t, w.copyAttempts)
			require.Contains(t, preview.Issues[0].Reason, "NUMBER(26,2)")

			report := m.Run(t.Context())
			require.True(t, report.PGOraclePreflight.CanStart)
			require.Equal(t, "structure_and_numeric", report.PGOraclePreflight.CheckScope)
			require.EqualValues(t, 2, report.PGOraclePreflight.RowsChecked)
			require.Equal(t, [][]string{{"Weights", "Id"}}, reader.numberScans)
			require.Empty(t, w.statements)
			require.Zero(t, r.snapshot.Tables[0].Info.Columns[0].Precision)
			require.Zero(t, w.configured["WEIGHTS"][0].Precision)
			require.EqualValues(t, 2, w.counts["READY"])
			if test.fail != "" {
				require.Zero(t, w.copyAttempts["WEIGHTS"])
				require.Empty(t, writer.fixedCopies)
				require.EqualValues(t, 7, w.counts["WEIGHTS"])
				require.Equal(t, 1, report.Data.Success)
				require.Equal(t, 1, report.Data.Failed)
				require.Contains(t, report.Data.Items[0].Error, test.fail)
				return
			}
			require.False(t, report.HasFailures())
			require.Equal(t, 2, report.Data.Success)
			require.EqualValues(t, 9, w.counts["WEIGHTS"])
			require.Len(t, writer.fixedCopies, 2)
			require.EqualValues(t, 26, writer.fixedCopies[1].Precision)
			require.EqualValues(t, 2, writer.fixedCopies[1].Scale)
			require.Contains(t, report.RowCounts, TableRowCount{Table: "WEIGHTS", Src: 2, Dst: 2, Match: true})
		})
	}
}
