package datamigrate

import (
	"context"
	"errors"
	"slices"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

type pgPartitionCommentReader struct {
	*partitionFlowReader
	queries   [][]string
	comments  []source.CommentInfo
	failReads int
}

func (r *pgPartitionCommentReader) DBType() string { return "postgres" }
func (r *pgPartitionCommentReader) GetComments(context.Context) ([]source.CommentInfo, error) {
	return nil, errors.New("unexpected schema-wide comment lookup")
}
func (r *pgPartitionCommentReader) GetCommentsForTables(_ context.Context, names []string) ([]source.CommentInfo, error) {
	r.queries = append(r.queries, slices.Clone(names))
	if len(r.queries) <= r.failReads {
		return nil, errors.New("comment catalog denied")
	}
	return r.comments, nil
}

type pgPartitionCommentWriter struct {
	*sqlServerPartitionRouteWriter
	writes []source.CommentInfo
}

func (w *pgPartitionCommentWriter) DBType() string { return w.profile.Product }
func (w *pgPartitionCommentWriter) Dialect() dialect.Dialect {
	if w.DBType() == "dameng" {
		return dialect.NewDaMeng()
	}
	return w.dia
}
func (w *pgPartitionCommentWriter) CountPartitionRows(ctx context.Context, table string, spec *source.PartitionSpec) (map[string]int64, error) {
	if w.DBType() == "dameng" {
		return w.partitionFlowWriter.CountPartitionRows(ctx, table, spec)
	}
	return w.sqlServerPartitionRouteWriter.CountPartitionRows(ctx, table, spec)
}
func (w *pgPartitionCommentWriter) CreateComment(_ context.Context, cm source.CommentInfo) error {
	w.writes = append(w.writes, cm)
	return nil
}

func pgCommentFixture(t *testing.T, dst string) (*Migrator, *pgPartitionCommentReader, *pgPartitionCommentWriter) {
	m, reader, writer := newPartitionFlow(t, "Root", "Low", "High", "Ordinary")
	r := &pgPartitionCommentReader{partitionFlowReader: reader, comments: []source.CommentInfo{
		{TableName: "Root", Comment: "分区父表"},
		{TableName: "Root", ColumnName: "Id", Comment: "父表'编号"},
		{TableName: "Low", Comment: "physical leaf"},
	}}
	r.roots["Low"], r.roots["High"] = "Root", "Root"
	r.specs["Root"] = partitionFlowSpec()
	r.specs["Root"].Method = "RANGE"
	w := &pgPartitionCommentWriter{sqlServerPartitionRouteWriter: &sqlServerPartitionRouteWriter{partitionFlowWriter: writer, dia: dialect.NewSQLServer()}}
	w.dia.SetSourceType("postgres")
	w.profile = partition.Profile{Product: dst, Version: "16", Schema: "Dst", Features: map[string]bool{partition.FeatureRange: true}}
	if dst == "sqlserver" {
		w.profile.Mode = "filegroup:PRIMARY"
		w.profile.Features["native_sqlserver"] = true
	} else {
		w.profile.Features["inline_oracle"] = true
		w.profile.Features["row_movement_clause"] = true
	}
	m.reader, m.writer, m.cfg.TargetDBType = r, w, dst
	m.cfg.Content, m.cfg.CaptureRepair = "schema_only", true
	return m, r, w
}

func TestPGPartitionComments(t *testing.T) {
	for _, dst := range []string{"dameng", "sqlserver"} {
		for _, mode := range []string{"all", "include", "exclude", "comments", "both", "data_only", "indexes"} {
			t.Run(dst+"/"+mode, func(t *testing.T) {
				m, r, w := pgCommentFixture(t, dst)
				scope := []string{"Root"}
				switch mode {
				case "all":
					scope = append(scope, "Ordinary")
				case "include":
					m.cfg.Mode, m.cfg.Filter = mode, "Root"
				case "exclude":
					m.cfg.Mode, m.cfg.Filter = mode, "Ordinary"
				case "comments", "indexes":
					m.cfg.Objects, m.cfg.TableNames = []string{mode}, scope
				case "both", "data_only":
					m.cfg.Mode, m.cfg.Filter, m.cfg.Content = "include", "Root", mode
					w.counts["Root"] = map[string]int64{"Dst.Low": 0, "Dst.High": 0}
				}
				report := m.Run(t.Context())
				require.False(t, report.HasFailures(), "tables=%+v data=%+v comments=%+v", report.Tables, report.Data, report.Comments)
				if mode == "data_only" || mode == "indexes" {
					require.Empty(t, r.queries)
					require.Empty(t, w.writes)
					require.Zero(t, report.Comments.Total)
					return
				}
				require.Equal(t, [][]string{scope}, r.queries)
				require.Equal(t, 2, report.Comments.Success)
				require.Len(t, w.writes, 2)
				require.Equal(t, "分区父表", w.writes[0].Comment)
				require.Equal(t, "父表'编号", w.writes[1].Comment)
				require.NotNil(t, report.RepairManifest)
				var sql []string
				for _, o := range report.RepairManifest.Objects {
					if o.Kind == "comment" {
						require.Equal(t, "succeeded", o.Status)
						require.Equal(t, "Root", o.SourceTable)
						sql = append(sql, o.DDL)
					}
				}
				require.Len(t, sql, 2)
				if dst == "sqlserver" {
					require.Contains(t, sql[0], "MS_Description")
					require.Contains(t, sql[1], "@level2name=N'Id'")
				} else {
					require.Contains(t, sql[0], "COMMENT ON TABLE")
					require.Contains(t, sql[1], "COMMENT ON COLUMN")
				}
				require.Contains(t, sql[1], "父表''编号")
				require.Nil(t, m.sourceDDLCache.comments)
			})
		}
	}
}

func TestPGCommentScopeAndCacheLifetime(t *testing.T) {
	m, r, w := pgCommentFixture(t, "sqlserver")
	r.metadataErrors["Ordinary"] = errors.New("blocked")
	p := m.PreflightPartitions(t.Context())
	require.True(t, p.CanStart)
	require.False(t, p.Ready)
	require.Equal(t, [][]string{{"Root"}}, r.queries)
	r.comments[0].Comment = "updated"
	report := m.Run(t.Context())
	require.Equal(t, 1, report.Tables.Failed)
	require.Equal(t, 2, report.Comments.Success)
	require.Equal(t, "updated", w.writes[0].Comment)
	require.Equal(t, [][]string{{"Root"}, {"Root"}}, r.queries)

	m.cfg.Objects, m.cfg.TableNames = []string{"comments"}, []string{"Low", "Ordinary"}
	report = m.Run(t.Context())
	require.True(t, report.HasFailures())
	require.Len(t, r.queries, 2)
	require.Len(t, w.writes, 2)
}

func TestPGCommentPreflightRetriesTransientRead(t *testing.T) {
	m, r, w := pgCommentFixture(t, "dameng")
	m.cfg.Mode, m.cfg.Filter = "include", "Ordinary"
	r.failReads = 1
	r.comments = []source.CommentInfo{{TableName: "Ordinary", Comment: "普通表"}}
	report := m.Run(t.Context())
	require.False(t, report.HasFailures())
	require.Equal(t, [][]string{{"Ordinary"}, {"Ordinary"}}, r.queries)
	require.Equal(t, r.comments, w.writes)
	require.Len(t, report.Warnings, 1)
	require.Contains(t, report.Warnings[0].Reason, "comment catalog denied")
}

func TestPGCommentsRespectSchemaOutcome(t *testing.T) {
	for _, stage := range []string{"create", "copy", "catalog"} {
		t.Run(stage, func(t *testing.T) {
			m, r, w := pgCommentFixture(t, "sqlserver")
			m.cfg.Mode, m.cfg.Filter, m.cfg.Content = "include", "Root", "both"
			switch stage {
			case "create":
				w.createErr = errors.New("create denied")
			case "copy":
				w.copyErr = errors.New("copy denied")
			case "catalog":
				r.failReads = 3
			}
			report := m.Run(t.Context())
			require.True(t, report.HasFailures())
			switch stage {
			case "create":
				require.Equal(t, 2, report.Comments.Failed)
				require.Equal(t, "dependency", report.Comments.Items[0].Stage)
				require.Empty(t, w.writes)
			case "copy":
				require.Equal(t, 1, report.Data.Failed)
				require.Equal(t, 2, report.Comments.Success)
				require.Len(t, w.writes, 2)
			case "catalog":
				require.Equal(t, 1, report.Tables.Success)
				require.Greater(t, len(r.queries), 1)
				require.Len(t, report.Comments.Items, 1)
				require.Contains(t, report.Comments.Items[0].Error, "comment catalog denied")
				require.Empty(t, w.writes)
			}
		})
	}
}
