package datamigrate

import (
	"context"
	"errors"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestMySQLZeroCharGuardUsesOriginalColumnNames(t *testing.T) {
	m, _ := newTestMigrator(&mockReader{}, &mockWriter{})
	cols := []string{"Other", "Zero"}
	rows := [][]any{{"", nil}, {nil, []byte{}}}
	require.NoError(t, m.checkMySQLZeroCharRows("Table", cols, rows))
	reason := errors.New("目标将空字符串转为 NULL")
	m.partitionState = &partitionRunState{tables: map[string]*PartitionTableResult{
		"Table": {mysqlEmptyRisk: map[string]error{"Zero": reason}},
	}}
	require.NoError(t, m.checkMySQLZeroCharRows("Other", cols, rows))
	require.NoError(t, m.checkMySQLZeroCharRows("Table", cols, rows[:1]))
	err := m.checkMySQLZeroCharRows("Table", cols, rows)
	require.ErrorIs(t, err, reason)
	require.ErrorContains(t, err, "表 Table 列 Zero 批内第 2 行")
}

func TestMySQLZeroCharGuardStopsPageBeforeWrite(t *testing.T) {
	for _, strategy := range []string{"serial", "offset", "stream", "range"} {
		t.Run(strategy, func(t *testing.T) {
			m, r, _ := newFullScanTest(strategy, "Mixed")
			if strategy == "serial" {
				m.cfg.MySQLReadStrategy, m.cfg.IntraTableParallel = "offset", 1
			}
			w := &mockWriter{}
			m.writer = w
			r.rows["Mixed"] = [][]any{{nil}, {""}, {[]byte{}}, {nil}}
			reason := errors.New("目标无法保留空字符串")
			m.partitionState = &partitionRunState{tables: map[string]*PartitionTableResult{
				"Mixed": {mysqlEmptyRisk: map[string]error{"Id": reason}},
			}}
			err := m.migrateTableData(t.Context(), "Mixed")
			require.ErrorIs(t, err, reason)
			require.ErrorContains(t, err, "表 Mixed 列 Id")
			require.Empty(t, w.copied)
		})
	}
}

type lateEmptyPartitionReader struct{ *partitionFlowReader }

func (*lateEmptyPartitionReader) FirstMySQLEmptyColumn(context.Context, string, []string) (string, error) {
	return "", nil
}

func (*lateEmptyPartitionReader) StreamPartitionRows(_ context.Context, _ string, _ int, consume func([]string, []string, [][]any) error) error {
	return consume([]string{"Id", "Flag"}, []string{"BIGINT", "CHAR"}, [][]any{{1, nil}, {11, []byte{}}})
}

func TestMySQLZeroCharGuardStopsOnlyAffectedPartitionRoot(t *testing.T) {
	m, r, w := newPartitionFlow(t, "Root", "Other")
	r.specs["Root"] = partitionFlowSpec()
	r.ddl["Root"].Columns = append(r.ddl["Root"].Columns, source.ColumnInfo{
		Name: "Flag", DataType: "char", FormattedType: "char(0)", IsNullable: true,
	})
	m.reader = &lateEmptyPartitionReader{r}
	m.cfg.PageSize = 2
	report := m.Run(t.Context())
	require.Equal(t, 2, report.Tables.Success)
	require.Equal(t, 1, report.Data.Failed)
	require.Len(t, report.Data.Items, 1)
	require.Contains(t, report.Data.Items[0].Error, "表 Root 列 Flag")
	require.NotContains(t, w.copied, "Root")
	require.Contains(t, w.copied, "Other")
}
