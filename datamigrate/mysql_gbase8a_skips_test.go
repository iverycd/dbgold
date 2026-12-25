package datamigrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

// Exercise accounting independently of the driver's binding tests. Pages
// contain good rows before and after the rejected ones.
type gbase8aSkipReader struct {
	*gbase8aPartitionFixture
	pages [][][]any
}

func (r *gbase8aSkipReader) StreamGBase8aRows(_ context.Context, _, _ string, _ []source.ColumnInfo, _ int, consume func([][]any) error) error {
	for _, page := range r.pages {
		if err := consume(page); err != nil {
			return err
		}
	}
	return nil
}

type gbase8aSkipWriter struct {
	*gbase8aPartitionFixture
}

func (w *gbase8aSkipWriter) CopyGBase8aBatchWithHooks(_ context.Context, _ string, _, _ []string, rows [][]any, hooks target.GBase8aBatchHooks) (int64, error) {
	var committed int64
	for i, row := range rows {
		if row[1] == "-2147483648" {
			if err := hooks.Skip(i, []int{1, 2}); err != nil {
				return committed, err
			}
		} else {
			w.rows[""]++
			committed++
			hooks.Committed(rows[i : i+1])
		}
	}
	return committed, nil
}

func TestGBase8aSkippedRowsReport(t *testing.T) {
	for _, scenario := range []string{"partial", "all", "save error", "source drift", "index error", "other check failed", "standalone"} {
		t.Run(scenario, func(t *testing.T) {
			p, err := planGBase8aPartitions(&source.TableDDLInfo{TableName: "Orders"}, true, nil)
			require.NoError(t, err)
			table := &gbase8aTable{result: p.PartitionTableResult, part: p, columns: []source.ColumnInfo{
				{Name: "OrderID", DataType: "bigint"}, {Name: "Number", DataType: "int"}, {Name: "Max", DataType: "bigint"},
			}}
			table.setPrimaryKey([]string{"OrderID"})
			good := []any{"5", 10, nil}
			bad := []any{[]byte("9007199254740993"), "-2147483648", []byte("18446744073709551615")}
			r := &gbase8aSkipReader{&gbase8aPartitionFixture{rows: map[string]int64{"": 6}}, [][][]any{{good, bad, bad}, {bad, bad, good}}}
			if scenario == "all" {
				r.pages = [][][]any{{bad, bad, bad}, {bad, bad, bad}}
			} else if scenario == "source drift" {
				r.rows[""]++
			}
			w := &gbase8aSkipWriter{&gbase8aPartitionFixture{rows: map[string]int64{"": 10}}}
			var saved []GBase8aSkippedRow
			logs := make(chan string, 20)
			m := &Migrator{log: NewLogger(logs), cfg: Config{PageSize: 3, MaxParallel: 1}}
			if scenario != "standalone" {
				m.cfg.SaveGBase8aSkippedRows = func(ctx context.Context, batch []GBase8aSkippedRow) error {
					if scenario == "save error" {
						return errors.New("disk full")
					}
					saved = append(saved, batch...)
					return nil
				}
			}
			metrics := &RunMetrics{metricState: &metricState{started: make(map[*metricTable]struct{})}}
			ctx := context.WithValue(t.Context(), metricContextKey{}, metrics)
			report := newMigrationReport()
			report.PartitionMigration = &PartitionPreflight{Ready: true, CanStart: true, SourceType: "mysql", TargetType: "gbase8a", Tables: []*PartitionTableResult{table.result}}
			m.copyGBase8aTables(ctx, r, w, []*gbase8aTable{table}, &report)
			close(logs)
			var lines []string
			for line := range logs {
				lines = append(lines, line)
			}
			require.Len(t, report.Warnings, 1)
			require.Equal(t, p.SkippedRows, report.Warnings[0].Count)
			require.Equal(t, p.SkippedRows, p.SkippedByPartition[""])
			require.Equal(t, metrics.value.Rows, p.CommittedRows)
			require.Len(t, report.DataIssues, 1)
			if scenario == "save error" {
				require.True(t, report.HasFailures())
				require.Empty(t, report.GBase8aSkipWarning())
				require.True(t, p.SkipDetailsIncomplete)
				require.Contains(t, p.Error, "disk full")
				require.EqualValues(t, 1, p.CommittedRows)
				return
			}
			require.Equal(t, rowCountMismatch, report.DataIssues[0].Kind)
			require.Len(t, report.RowCounts, 1)
			require.False(t, report.RowCounts[0].Match)
			require.Len(t, p.SkippedSamples, 3)
			if scenario == "all" || scenario == "source drift" {
				require.True(t, report.HasFailures())
				require.Empty(t, report.GBase8aSkipWarning())
				require.Equal(t, "failed", p.Status)
				if scenario == "all" {
					require.Contains(t, p.Error, "全部")
					require.EqualValues(t, 6, p.SkippedRows)
					require.Zero(t, p.CommittedRows)
				}
				return
			}
			require.Equal(t, "incomplete", p.Status)
			require.Equal(t, 1, report.Data.Incomplete)
			require.Zero(t, report.Data.Success)
			require.Zero(t, report.Data.Failed)
			require.Empty(t, p.Error)
			require.EqualValues(t, 10, p.AppendBaseline)
			require.EqualValues(t, 2, p.CommittedRows)
			require.EqualValues(t, 4, p.SkippedRows)
			require.Equal(t, int64(2)*EstimateRowBytes(good), metrics.value.Bytes)
			require.Equal(t, TableRowCount{Table: "orders", Src: 6, Dst: 2}, report.RowCounts[0])
			require.Equal(t, 1, strings.Count(strings.Join(lines, "\n"), "已跳过 4 行"))
			if scenario == "standalone" {
				saved = p.SkippedDetails
			} else {
				require.Empty(t, p.SkippedDetails)
			}
			require.Len(t, saved, 4)
			for i, detail := range saved {
				require.Equal(t, GBase8aSkippedRow{
					Table: "Orders", Row: int64(i + 2), Key: map[string]string{"OrderID": "9007199254740993"},
					Values: map[string]string{"Number": "-2147483648", "Max": "18446744073709551615"},
				}, detail)
			}
			if scenario == "index error" {
				report.Indexes.Failed++
			}
			if scenario == "other check failed" {
				report.addDataIssue("Orders", "orders", verificationError, "failed")
			}
			if scenario == "index error" || scenario == "other check failed" {
				require.True(t, report.HasFailures())
				require.Empty(t, report.GBase8aSkipWarning())
				return
			}
			require.False(t, report.HasFailures())
			require.Contains(t, report.GBase8aSkipWarning(), "跳过 4 行")
			raw, err := json.Marshal(report)
			require.NoError(t, err)
			require.Equal(t, 3, strings.Count(string(raw), "18446744073709551615"))
			var history MigrationReport
			require.NoError(t, json.Unmarshal(raw, &history))
			require.Equal(t, report.GBase8aSkipWarning(), history.GBase8aSkipWarning())
		})
	}
}

func TestGBase8aSkippedRowsPerLeaf(t *testing.T) {
	for _, drift := range []bool{false, true} {
		t.Run(fmt.Sprint("drift=", drift), func(t *testing.T) {
			p, r, w := newGBase8aPartitionFixture(t)
			n, err := p.Copy(t.Context(), r, w, "orders", nil, 10, func(leaf string, offset int64, rows [][]any) (int64, int64, error) {
				require.Zero(t, offset)
				w.rows["dst."+strings.ToLower(leaf)]++
				return 1, int64(len(rows)) - 1, nil
			})
			require.NoError(t, err)
			require.EqualValues(t, 2, n)
			require.Equal(t, map[string]int64{"src.A": 1}, p.SkippedByPartition)
			if drift {
				w.rows["dst.a"]--
				w.rows["dst.b"]++
			}
			count, err := p.Verify(t.Context(), r, w, "orders")
			require.Equal(t, TableRowCount{Table: "orders", Src: 3, Dst: 2}, count)
			if drift {
				require.ErrorContains(t, err, "分区 A")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGBase8aSkippedRowsBoundedBatches(t *testing.T) {
	table := &gbase8aTable{
		result:  &PartitionTableResult{SourceTable: "Orders", TargetTable: "orders"},
		columns: []source.ColumnInfo{{Name: "id", DataType: "binary"}, {Name: "n", DataType: "int"}, {Name: "u", DataType: "bigint"}},
	}
	table.setPrimaryKey([]string{"id"})
	rows := make([][]any, 503)
	for i := range rows {
		rows[i] = []any{[]byte{0, 255}, "-2147483648", "18446744073709551615"}
	}
	var details []GBase8aSkippedRow
	var sizes []int
	m := &Migrator{}
	m.cfg.SaveGBase8aSkippedRows = func(_ context.Context, batch []GBase8aSkippedRow) error {
		sizes = append(sizes, len(batch))
		details = append(details, batch...)
		return nil
	}
	n, skipped, err := m.writeGBase8aPage(t.Context(), &gbase8aSkipWriter{}, table, "P0", 10, rows)
	require.NoError(t, err)
	require.Zero(t, n)
	require.EqualValues(t, len(rows), skipped)
	require.Equal(t, []int{250, 250, 3}, sizes)
	require.Len(t, table.result.SkippedSamples, 3)
	require.Empty(t, table.result.SkippedDetails)
	for i, detail := range details {
		require.Equal(t, "P0", detail.Partition)
		require.Equal(t, "0x00FF", detail.Key["id"])
		require.EqualValues(t, i+11, detail.Row)
	}
}

func TestGBase8aSkipWarningRequiresEveryTableVerified(t *testing.T) {
	partial := &PartitionTableResult{SourceTable: "A", TargetTable: "a", Status: "incomplete", CommittedRows: 99, SkippedRows: 1}
	complete := &PartitionTableResult{SourceTable: "B", TargetTable: "b", Status: "succeeded", CommittedRows: 3}
	report := MigrationReport{
		PartitionMigration: &PartitionPreflight{Ready: true, CanStart: true, SourceType: "mysql", TargetType: "gbase8a", Tables: []*PartitionTableResult{partial, complete}},
		Data:               CategoryReport{Total: 2, Success: 1, Incomplete: 1},
		RowCounts:          []TableRowCount{{Table: "b", Src: 3, Dst: 3, Match: true}, {Table: "a", Src: 100, Dst: 99}},
		DataIssues:         []DataIssue{{Table: "A", TargetTable: "a", Kind: rowCountMismatch}},
	}
	require.NotEmpty(t, report.GBase8aSkipWarning())
	require.False(t, report.HasFailures())
	report.RowCounts[0].Match = false
	require.True(t, report.HasFailures())
	report.RowCounts[0].Match = true
	report.PartitionMigration.Ready = false
	require.True(t, report.HasFailures())
	report.PartitionMigration.Ready = true
	report.PartitionMigration.TargetType = "mysql"
	require.True(t, report.HasFailures())
	report.PartitionMigration.TargetType = "gbase8a"
	report.RowCounts = report.RowCounts[1:]
	require.True(t, report.HasFailures())
}
