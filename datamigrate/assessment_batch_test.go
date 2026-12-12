package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

type assessmentBatchReader struct {
	*partitionFlowReader
	listed, singles     []string
	partitions, columns [][]string
	failColumns         int
	failPartition       int
	omit                string
	cancel              context.CancelFunc
}

func (r *assessmentBatchReader) ListTablesByName(_ context.Context, names []string) ([]string, error) {
	r.listed = slices.Clone(names)
	return slices.DeleteFunc(slices.Clone(r.tables), func(s string) bool { return !slices.Contains(names, s) }), nil
}

func (r *assessmentBatchReader) NonPartitionedTables(_ context.Context, tables []string) (map[string]bool, error) {
	r.partitions = append(r.partitions, slices.Clone(tables))
	ordinary := make(map[string]bool, len(tables))
	for _, name := range tables {
		ordinary[name] = r.metadataErrors[name] == nil && r.specs[name] == nil
	}
	if len(r.partitions) == r.failPartition {
		return ordinary, errors.New("partition batch failed")
	}
	return ordinary, nil
}

func (r *assessmentBatchReader) AssessmentTableDDLInfos(ctx context.Context, tables []string) (map[string]*source.TableDDLInfo, error) {
	r.columns = append(r.columns, slices.Clone(tables))
	if r.cancel != nil {
		r.cancel()
		return nil, ctx.Err()
	}
	out := make(map[string]*source.TableDDLInfo, len(tables))
	for _, name := range tables {
		if name != r.omit {
			out[name] = r.ddl[name]
		}
	}
	if len(r.columns) == r.failColumns {
		return out, errors.New("incomplete source catalog")
	}
	return out, nil
}

func (r *assessmentBatchReader) GetTableDDLInfo(ctx context.Context, name string) (*source.TableDDLInfo, error) {
	r.singles = append(r.singles, name)
	return r.mockReader.GetTableDDLInfo(ctx, name)
}

func (r *assessmentBatchReader) GetPrimaryKey(context.Context, string) ([]string, error) {
	panic("assessment fetched a primary key solely for display")
}

func (r *assessmentBatchReader) GetCommentsForTables(context.Context, []string) ([]source.CommentInfo, error) {
	panic("assessment fetched scoped comments")
}

func (r *assessmentBatchReader) GetComments(context.Context) ([]source.CommentInfo, error) {
	panic("assessment fetched all comments")
}

type assessmentBatchWriter struct {
	*mockWriter
	tables    [][]string
	existing  map[string]bool
	failBatch int
}

func (w *assessmentBatchWriter) DBType() string           { return "dameng" }
func (w *assessmentBatchWriter) Dialect() dialect.Dialect { return dialect.NewDaMeng() }
func (w *assessmentBatchWriter) AssessmentExistingTables(_ context.Context, tables []string) (map[string]bool, error) {
	w.tables = append(w.tables, slices.Clone(tables))
	if len(w.tables) == w.failBatch {
		return nil, errors.New("target catalog unavailable")
	}
	existing := map[string]bool{}
	for _, table := range tables {
		if w.existing[table] {
			existing[table] = true
		}
	}
	return existing, nil
}

func newBatchAssessment(t *testing.T, names ...string) (*Migrator, *assessmentBatchReader, *assessmentBatchWriter) {
	t.Helper()
	m, reader, _ := newPartitionFlow(t, names...)
	r := &assessmentBatchReader{partitionFlowReader: reader}
	w := &assessmentBatchWriter{mockWriter: &mockWriter{}}
	m.reader, m.writer, m.cfg.TargetDBType = r, w, w.DBType()
	return m, r, w
}

func assessmentBatchNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("Orders%03d", i)
	}
	return names
}

func TestAssessmentMySQLDamengBatches(t *testing.T) {
	names := assessmentBatchNames(562)
	m, r, w := newBatchAssessment(t, names...)
	r.primary = []source.IndexInfo{{TableName: names[0], IndexName: "PRIMARY", IsPrimary: true, IsUnique: true, Columns: []string{"Id"}}}
	w.existing = map[string]bool{"ORDERS000": true, "ORDERS200": true, "ORDERS561": true}
	report := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)

	batches := [][]string{names[:200], names[200:400], names[400:]}
	require.Equal(t, batches, r.partitions)
	require.Equal(t, batches, r.columns)
	require.Empty(t, r.metadataCalls)
	require.Empty(t, r.singles)
	targets := slices.Clone(names)
	for i := range targets {
		targets[i] = strings.ToUpper(targets[i])
	}
	require.Equal(t, [][]string{targets[:200], targets[200:400], targets[400:]}, w.tables)
	require.Empty(t, w.created)
	require.Empty(t, w.copied)
	require.Empty(t, r.pageReads)
	require.Zero(t, report.Counts.Blocked)
	require.Equal(t, 1, report.Counts.Warning)
	var passed []string
	for _, item := range report.Items {
		if item.Status == "warning" {
			require.Equal(t, "existing", item.Kind)
			require.Empty(t, item.Table, "one warning for all existing tables")
		}
		if item.Status == "passed" && item.Table != "" {
			require.Equal(t, "table", item.Kind)
			passed = append(passed, item.Table)
		}
	}
	require.ElementsMatch(t, names, passed)
}

func TestAssessmentMySQLDamengBatchesRespectScopeAndBlockers(t *testing.T) {
	selected := []string{"First", "BadPartition", "BadColumn", "Shop", "shop", "Last"}
	for _, mode := range []string{"include", "exclude"} {
		t.Run(mode, func(t *testing.T) {
			m, r, w := newBatchAssessment(t, append(slices.Clone(selected), "Outside")...)
			m.cfg.Mode, m.cfg.Filter = mode, "Outside"
			if mode == "include" {
				m.cfg.Filter = strings.Join(selected, ",")
			}
			r.metadataErrors["BadPartition"] = errors.New("unreadable partition metadata")
			r.ddl["BadColumn"].Columns = append(r.ddl["BadColumn"].Columns, source.ColumnInfo{Name: "ID", DataType: "int"})
			report := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
			if mode == "include" {
				require.Equal(t, selected, r.listed)
			}
			require.Equal(t, [][]string{selected}, r.partitions)
			require.Equal(t, map[string]int{"BadPartition": 1}, r.metadataCalls)
			require.Equal(t, [][]string{{"First", "BadColumn", "Last"}}, r.columns)
			require.Empty(t, r.singles)
			require.Equal(t, [][]string{{"FIRST", "LAST"}}, w.tables)
			var blocked []string
			for _, item := range report.Items {
				if item.Status == "blocked" {
					blocked = append(blocked, item.Table)
				}
			}
			require.ElementsMatch(t, []string{"BadPartition", "BadColumn", "Shop", "shop"}, blocked)
		})
	}
}

func TestAssessmentMySQLDamengBatchFallback(t *testing.T) {
	names := assessmentBatchNames(402)
	m, r, w := newBatchAssessment(t, names...)
	r.omit, r.failColumns, r.failPartition = names[7], 2, 3
	w.failBatch, w.existing = 2, map[string]bool{"ORDERS401": true}
	report := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	require.Equal(t, map[string]int{names[400]: 1, names[401]: 1}, r.metadataCalls)
	require.Len(t, r.columns, 3)
	require.Equal(t, append([]string{names[7]}, names[200:400]...), r.singles)
	require.Len(t, w.tables, 3)
	require.Zero(t, report.Counts.Blocked)

	// The mock cannot perform a single-table target lookup. Only the failed
	// batch should be unchecked, and later batches must still report conflicts.
	var unchecked []string
	warnings := 0
	for _, item := range report.Items {
		if item.Kind == "existing" {
			switch item.Status {
			case "unchecked":
				unchecked = append(unchecked, item.Table)
			case "warning":
				warnings++
			}
		}
	}
	require.ElementsMatch(t, names[200:400], unchecked)
	require.Equal(t, 1, warnings)
}

func TestAssessmentMySQLDamengBatchCancellation(t *testing.T) {
	m, r, w := newBatchAssessment(t, assessmentBatchNames(201)...)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.cancel = cancel
	m.AssessCompatibility(ctx, AssessmentOptions{}, nil)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Len(t, r.columns, 1)
	require.Empty(t, r.singles)
	require.Empty(t, w.tables)
}

func TestAssessmentMySQLDamengBatchAppendRequiresConfirmedTarget(t *testing.T) {
	for _, failed := range []bool{false, true} {
		m, _, w := newBatchAssessment(t, "Orders", "Products")
		m.cfg.Content = "data_only"
		if failed {
			w.failBatch = 1
		}
		report := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
		require.Equal(t, [][]string{{"ORDERS", "PRODUCTS"}}, w.tables)
		if !failed {
			require.Equal(t, 2, report.Counts.Blocked)
			continue
		}
		// A failed catalog read is not evidence that an append target is missing.
		require.Zero(t, report.Counts.Blocked)
		var unknown []string
		for _, item := range report.Items {
			if item.Kind == "existing" && item.Status == "unchecked" {
				unknown = append(unknown, item.Table)
			}
		}
		require.ElementsMatch(t, []string{"Orders", "Products"}, unknown)
	}
}

type assessmentPartitionReader struct {
	*assessmentBatchReader
	keys []string
}

func (r *assessmentPartitionReader) GetPrimaryKeys(context.Context) ([]source.IndexInfo, error) {
	panic("unexpected unscoped primary key read")
}

func (r *assessmentPartitionReader) AssessmentPartitionIndexes(_ context.Context, table string) ([]source.IndexInfo, error) {
	r.keys = append(r.keys, table)
	return []source.IndexInfo{{TableName: table, IndexName: "uk", Locality: "local", Columns: []string{"Other"}, IsUnique: true}}, nil
}

func TestAssessmentSelectedMySQLPartitionChecksLocalUniqueKeys(t *testing.T) {
	m, base, dst := newPartitionFlow(t, "Outside", "Root", "Plain")
	r := &assessmentPartitionReader{assessmentBatchReader: &assessmentBatchReader{partitionFlowReader: base}}
	r.specs["Root"] = partitionFlowSpec()
	dst.profile = partition.Profile{Product: "dameng", Version: "8", Schema: "Dst", Features: map[string]bool{"inline_oracle": true, partition.FeatureRange: true}}
	m.reader, m.writer = r, &mysqlDMPartitionWriter{dst}
	m.cfg.TargetDBType, m.cfg.Mode, m.cfg.Filter = "dameng", "include", "Root,Plain"
	p := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	require.Equal(t, []string{"Root"}, r.keys, "%+v", p.Items)
	require.Equal(t, []string{"Root"}, r.singles)
	require.Equal(t, [][]string{{"Plain"}}, r.columns)
	require.Equal(t, 1, p.Counts.Blocked)
	require.Equal(t, "Root", p.Items[0].Table)
	require.Contains(t, p.Items[0].Reason, "LOCAL 唯一索引")
}
