package datamigrate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestPGMySQLPreparationLogsOnlyDuringExecution(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	reader := &pgPlanReader{snapshot: &source.PGSnapshot{Profile: source.PGProfile{Schema: "public"}, Tables: []source.PGTable{pgPartialTable("T", "int4")}}}
	writer := &pgPlanWriter{db: db}
	job := &Job{LogCh: make(chan string, 128)}
	m := NewMigrator(reader, writer, job, Config{Mode: "all", Content: "schema_only"})
	const grant = "GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'"

	expectPGEmptyTarget(mock, grant)
	require.True(t, m.PreflightPGMySQL(context.Background()).Ready)
	require.Empty(t, job.LogCh)
	require.Zero(t, writer.mutations)

	expectPGEmptyTarget(mock, grant)
	expectPGTextRecheck(mock)
	report := m.Run(context.Background())
	require.False(t, report.HasFailures())
	require.Equal(t, 1, writer.mutations)
	require.NoError(t, mock.ExpectationsWereMet())

	logs := strings.Join(drainLogs(job), "\n")
	require.Equal(t, 1, strings.Count(logs, "正在生成迁移计划…"))
	for _, message := range []string{
		"正在读取源库元数据…", "读取源库元数据完成，耗时",
		"正在检查目标库结构及依赖…", "检查目标库结构及依赖完成，耗时",
		"正在检查字符默认值…", "检查字符默认值完成，耗时",
		"正在复核目标库字符配置…", "复核目标库字符配置完成，耗时",
		"迁移计划已生成，开始执行",
	} {
		_, after, found := strings.Cut(logs, message)
		require.True(t, found, "missing or out-of-order log %q in %s", message, logs)
		logs = after
	}
}

func TestPGMySQLPreparationLogsExplainStoppedStages(t *testing.T) {
	for _, tc := range []struct {
		name            string
		sourceErr       error
		defaultMismatch bool
		recheckErr      error
		want            string
	}{
		{name: "source failure", sourceErr: errors.New("catalog unavailable"), want: "读取源库元数据失败，耗时"},
		{name: "source cancelled", sourceErr: context.Canceled, want: "读取源库元数据已取消，耗时"},
		{name: "default blocker", defaultMismatch: true, want: "检查字符默认值完成，发现 1 个阻止项，耗时"},
		{name: "final recheck timeout", recheckErr: context.DeadlineExceeded, want: "复核目标库字符配置超时，耗时"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			reader := &pgPlanReader{err: tc.sourceErr, snapshot: &source.PGSnapshot{Profile: source.PGProfile{Schema: "public"}, Tables: []source.PGTable{pgPartialTable("T", "int4")}}}
			writer := &pgPlanWriter{db: db}
			job := &Job{LogCh: make(chan string, 128)}
			m := NewMigrator(reader, writer, job, Config{Mode: "all", Content: "schema_only"})
			if tc.sourceErr == nil {
				expectPGEmptyTarget(mock, "GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'")
			}
			if tc.defaultMismatch {
				value := "'hello'::text"
				reader.snapshot.Tables[0].Info.Columns[0] = source.ColumnInfo{Name: "text_value", DataType: "text", Default: &value}
				mock.ExpectQuery(`SELECT 0,CAST`).WithArgs([]byte("hello")).WillReturnRows(sqlmock.NewRows([]string{"id", "back", "length", "weight"}).AddRow(0, []byte("?"), 1, nil))
			}
			if tc.recheckErr != nil {
				mock.ExpectQuery(`SELECT DEFAULT_CHARACTER_SET_NAME,DEFAULT_COLLATION_NAME`).WillReturnError(tc.recheckErr)
			}

			report := m.Run(context.Background())
			require.True(t, report.HasFailures())
			require.Zero(t, writer.mutations)
			require.NoError(t, mock.ExpectationsWereMet())
			logs := strings.Join(drainLogs(job), "\n")
			require.Contains(t, logs, tc.want)
			require.NotContains(t, logs, "迁移计划已生成，开始执行")
		})
	}
}
