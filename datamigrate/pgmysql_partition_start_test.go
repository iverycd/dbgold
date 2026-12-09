package datamigrate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type pgTaskPartitionReader struct {
	*pgPartitionScopeReader
	listErr   error
	listCalls int
}

func (r *pgTaskPartitionReader) ListTables(ctx context.Context) ([]string, error) {
	r.listCalls++
	if r.listErr != nil {
		return nil, r.listErr
	}
	return r.pgPartitionScopeReader.ListTables(ctx)
}

func TestPGMySQLTaskReportsPartitionPreparationStops(t *testing.T) {
	for _, tc := range []struct {
		name    string
		listErr error
		objects []string
		want    string
	}{
		{
			name:    "data migration could not read the partition catalog",
			listErr: errors.New("catalog permission denied"),
			want:    "catalog permission denied",
		},
		{
			name:    "object migration had no usable partition root",
			objects: []string{"indexes"},
			want:    "unproven native partition",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, base, _ := newPGPartitionScope(t)
			reader := &pgTaskPartitionReader{pgPartitionScopeReader: base, listErr: tc.listErr}
			m.reader = reader
			if len(tc.objects) > 0 {
				m.cfg.Objects = tc.objects
				m.cfg.TableNames = []string{"Blocked"}
			}

			report := m.Run(context.Background())

			require.True(t, report.HasFailures())
			require.NotNil(t, report.PartitionMigration)
			require.False(t, report.PartitionMigration.CanStart)
			require.Len(t, report.Tables.Items, 1)
			require.Contains(t, report.Tables.Items[0].Error, tc.want)
			require.Zero(t, m.writer.(*pgPlanWriter).mutations)
			require.Equal(t, 1, reader.listCalls)
			require.Nil(t, reader.scoped)
			var logs []string
			for len(m.log.ch) > 0 {
				logs = append(logs, <-m.log.ch)
			}
			output := strings.Join(logs, "\n")
			require.Equal(t, 1, strings.Count(output, "正在生成迁移计划"))
			require.Contains(t, output, "任务终止")
			require.Contains(t, output, tc.want)
		})
	}
}

func TestPGMySQLSelectedViewTaskReturnsPartitionPreparationError(t *testing.T) {
	m, base, _ := newPGPartitionScope(t)
	reader := &pgTaskPartitionReader{pgPartitionScopeReader: base, listErr: errors.New("cannot read partition catalog")}
	m.reader = reader
	m.cfg.ViewNames = []string{"Selected"}

	report, results := m.RunSelectedViews(context.Background())

	require.True(t, report.HasFailures())
	require.NotNil(t, report.Preflight)
	require.False(t, report.Preflight.CanStart)
	require.Len(t, results, 1)
	require.Contains(t, results[0].Error, "cannot read partition catalog")
	require.Equal(t, 1, reader.listCalls)
	require.Zero(t, m.writer.(*pgPlanWriter).mutations)
}
