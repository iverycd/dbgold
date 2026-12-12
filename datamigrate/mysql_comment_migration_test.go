package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

type mysqlCommentMigrationReader struct {
	*mockReader
	src      string
	queries  [][]string
	comments []source.CommentInfo
}

func (r *mysqlCommentMigrationReader) DBType() string { return r.src }
func (r *mysqlCommentMigrationReader) GetComments(context.Context) ([]source.CommentInfo, error) {
	r.queries = append(r.queries, nil)
	return nil, errors.New("unexpected schema-wide comment query")
}
func (r *mysqlCommentMigrationReader) GetCommentsForTables(_ context.Context, tables []string) ([]source.CommentInfo, error) {
	r.queries = append(r.queries, slices.Clone(tables))
	return r.comments, nil
}

func mysqlCommentMigrationFixture(src string) (*Migrator, *mysqlCommentMigrationReader, *oracleCommentWriter) {
	r := &mysqlCommentMigrationReader{src: src, mockReader: &mockReader{
		tables: []string{"MixedCase", "Outside"},
		ddl: map[string]*source.TableDDLInfo{
			"MixedCase": {TableName: "MixedCase", Columns: []source.ColumnInfo{{Name: "ID", DataType: "int"}}},
			"Outside":   {TableName: "Outside", Columns: []source.ColumnInfo{{Name: "ID", DataType: "int"}}},
		},
	}}
	w := &oracleCommentWriter{oracleMySQLTestWriter: &oracleMySQLTestWriter{mockWriter: &mockWriter{}, counts: map[string]int64{}}}
	cfg := Config{TargetDBType: "mysql", TargetSchema: "dst", Mode: "include", Filter: "MixedCase", Content: "schema_only", PageSize: 10, MaxParallel: 1, CaptureRepair: true}
	return NewMigrator(r, w, &Job{LogCh: make(chan string, 512)}, cfg), r, w
}

func TestMySQLCommentMigrationModes(t *testing.T) {
	for _, src := range []string{"mysql", "dameng"} {
		for _, mode := range []string{"schema_only", "both", "data_only", "comments", "indexes"} {
			t.Run(src+"/"+mode, func(t *testing.T) {
				m, r, w := mysqlCommentMigrationFixture(src)
				r.comments = []source.CommentInfo{
					{TableName: "MixedCase", Comment: "表 '备注'"},
					{TableName: "MixedCase", ColumnName: "ID", Comment: "列 '备注' \\path\n下一行"},
					{TableName: "Outside", ColumnName: "ID", Comment: "outside"},
				}
				switch mode {
				case "comments", "indexes":
					m.cfg.Mode, m.cfg.Filter = "all", ""
					m.cfg.Objects, m.cfg.TableNames = []string{mode}, []string{"MixedCase"}
				case "schema_only":
					m.cfg.Mode, m.cfg.Filter, m.cfg.CaptureRepair = "exclude", "Outside", false
				default:
					m.cfg.Content = mode
				}
				m.cfg.LowerCaseNames = mode != "both"
				report := m.Run(t.Context())
				require.False(t, report.HasFailures(), "%+v", report)
				if mode == "data_only" || mode == "indexes" {
					require.Empty(t, r.queries)
					require.Empty(t, w.prepared)
					require.Empty(t, w.executed)
					require.Zero(t, report.Comments.Total)
					return
				}
				require.Equal(t, [][]string{{"MixedCase"}}, r.queries)
				require.Equal(t, 2, report.Comments.Total)
				require.Equal(t, 2, report.Comments.Success)
				require.Len(t, w.prepared, 2)
				require.Len(t, w.executed, 2)
				table, col := "mixedcase", "id"
				if mode == "both" {
					table, col = "MixedCase", "ID"
				}
				require.Equal(t, "ALTER TABLE `dst`.`"+table+"` COMMENT = '表 ''备注'''", w.executed[0])
				require.Equal(t, "ALTER TABLE `dst`.`"+table+"` MODIFY COLUMN `"+col+"` bigint NOT NULL COMMENT '列 ''备注'' \\path\n下一行'", w.executed[1])
				if mode == "comments" {
					require.Empty(t, w.created)
					require.Zero(t, report.Data.Total)
				}
			})
		}
	}
}

func mysqlMigrationComments(t *testing.T, report MigrationReport) map[string]repair.Object {
	t.Helper()
	require.NotNil(t, report.RepairManifest)
	comments := map[string]repair.Object{}
	for _, o := range report.RepairManifest.Objects {
		if o.Kind == "comment" {
			require.NotNil(t, o.Comment)
			require.NotContains(t, comments, o.Comment.ColumnName)
			comments[o.Comment.ColumnName] = o
		}
	}
	return comments
}

func TestMySQLCommentMigrationLengths(t *testing.T) {
	for _, src := range []string{"mysql", "dameng"} {
		for _, suffix := range []string{"", "超"} {
			t.Run(fmt.Sprintf("%s/over=%v", src, suffix != ""), func(t *testing.T) {
				m, r, w := mysqlCommentMigrationFixture(src)
				m.cfg.LowerCaseNames = true
				table, col := strings.Repeat("表", 2047)+"🌏", strings.Repeat("列", 1023)+"🌏"
				r.comments = []source.CommentInfo{{TableName: "MixedCase", Comment: table + suffix}, {TableName: "MixedCase", ColumnName: "ID", Comment: col + suffix}}
				original := slices.Clone(r.comments)
				report := m.Run(t.Context())
				require.False(t, report.HasFailures(), "%+v", report)
				require.Equal(t, original, r.comments)
				require.Equal(t, 2, report.Comments.Success)
				require.Empty(t, report.AutoRepairs)
				saved := mysqlMigrationComments(t, report)
				require.Len(t, saved, 2)
				for name, text := range map[string]string{"": table, "id": col} {
					o := saved[name]
					require.Equal(t, "succeeded", o.Status)
					require.Equal(t, text, o.Comment.Comment)
					require.Len(t, o.Units, 1)
					require.Equal(t, "succeeded", o.Units[0].Status)
					require.Contains(t, w.executed, o.Units[0].SQL)
					require.Contains(t, o.Units[0].SQL, "'"+text+"'")
				}
				if suffix == "" {
					require.Empty(t, report.Warnings)
					return
				}
				require.Len(t, report.Warnings, 2)
				logs := strings.Join(drainLogs(m.job), "\n")
				require.Contains(t, logs, "表注释截断 [mixedcase]")
				require.Contains(t, logs, "列注释截断 [mixedcase.id]")
				limits := map[string]int{"": 2048, "ID": 1024}
				for _, warning := range report.Warnings {
					require.Equal(t, "MixedCase", warning.Table)
					require.Equal(t, int64(1), warning.Count)
					require.Contains(t, limits, warning.Column)
					limit := limits[warning.Column]
					require.Contains(t, warning.Reason, fmt.Sprint(limit+1))
					require.Contains(t, warning.Reason, fmt.Sprint(limit))
					require.Contains(t, logs, warning.Reason)
					delete(limits, warning.Column)
				}
				require.Empty(t, limits)
			})
		}
	}
}

func TestMySQLCommentMigrationFailures(t *testing.T) {
	for _, src := range []string{"mysql", "dameng"} {
		t.Run(src, func(t *testing.T) {
			m, r, w := mysqlCommentMigrationFixture(src)
			m.cfg.Objects = []string{"comments"}
			w.prepareFailed, w.writeFailed = "ReadFail", "WriteFail"
			r.comments = []source.CommentInfo{
				{TableName: "MixedCase", ColumnName: "ReadFail", Comment: "read"},
				{TableName: "MixedCase", ColumnName: "WriteFail", Comment: strings.Repeat("中", 1025)},
				{TableName: "MixedCase", ColumnName: "ID", Comment: "healthy"},
			}
			report := m.Run(t.Context())
			require.Equal(t, 2, report.Comments.Failed)
			require.Equal(t, 1, report.Comments.Success)
			require.Len(t, report.Warnings, 1)
			require.Equal(t, "WriteFail", report.Warnings[0].Column)
			require.Len(t, w.executed, 2)
			require.Len(t, report.Comments.Items, 2)
			require.Equal(t, "preflight", report.Comments.Items[0].Stage)
			require.Equal(t, "execute", report.Comments.Items[1].Stage)
			require.Equal(t, w.executed[0], report.Comments.Items[1].DDL)
			saved := mysqlMigrationComments(t, report)
			require.Equal(t, "failed", saved["ReadFail"].Status)
			require.Empty(t, saved["ReadFail"].Units)
			require.Contains(t, saved["ReadFail"].Error, "SHOW CREATE unavailable")
			write := saved["WriteFail"]
			require.Equal(t, "failed", write.Status)
			require.Equal(t, strings.Repeat("中", 1024), write.Comment.Comment)
			require.Len(t, write.Units, 1)
			require.True(t, write.Units[0].Selected)
			require.Equal(t, "failed", write.Units[0].Status)
			require.Equal(t, "succeeded", saved["ID"].Status)
		})
		t.Run(src+"/cancel", func(t *testing.T) {
			m, r, w := mysqlCommentMigrationFixture(src)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w.onExecute = cancel
			r.comments = []source.CommentInfo{{TableName: "MixedCase", Comment: "first"}, {TableName: "MixedCase", ColumnName: "ID", Comment: "later"}}
			m.Run(ctx)
			require.Len(t, w.prepared, 1)
			require.Len(t, w.executed, 1)
		})
	}
}

func TestMySQLCommentMigrationRecovery(t *testing.T) {
	for _, src := range []string{"mysql", "dameng"} {
		t.Run(src, func(t *testing.T) {
			base, _, cfg, table, ops, _ := recoveryFixture(t)
			_, r, w := mysqlCommentMigrationFixture(src)
			r.mockReader = base.mockReader
			w.columnType = "varchar(80)"
			// Older pending column comments can have no executable SQL at all.
			column := repair.Object{Kind: "comment", Schema: "dst", Table: table.Table, ColumnMapping: map[string]string{"ID": "old"}, Comment: &source.CommentInfo{TableName: table.Table, ColumnName: "old", Comment: strings.Repeat("列", 1025)}}
			tbl := repair.Object{Kind: "comment", Schema: "dst", Table: table.Table, Comment: &source.CommentInfo{TableName: table.Table, Comment: strings.Repeat("表", 2049)}}
			p, err := previewRecovery(t.Context(), r, w, cfg, table, []repair.Object{column, tbl}, nil, ops)
			require.NoError(t, err)
			require.Len(t, p.Related, 2)
			got := p.Related[0]
			require.Equal(t, "renamed", got.Comment.ColumnName)
			require.Equal(t, strings.Repeat("列", 1024), got.Comment.Comment)
			require.Equal(t, strings.Repeat("表", 2048), p.Related[1].Comment.Comment)
			require.Contains(t, got.SuggestedDDL, "`renamed` varchar(80) NOT NULL")
			require.True(t, got.RequiresReview)
			require.Len(t, got.Units, 1)
			require.Equal(t, got.SuggestedDDL, got.Units[0].SQL)
			column.Units = []repair.Unit{{SQL: "edited", OriginalSQL: "original"}}
			p, err = previewRecovery(t.Context(), r, w, cfg, table, []repair.Object{column}, nil, ops)
			require.NoError(t, err)
			require.Len(t, p.Related, 1)
			require.Equal(t, column.Units, p.Related[0].Units)
			require.Equal(t, got.SuggestedDDL, p.Related[0].SuggestedDDL)
			require.True(t, p.Related[0].RequiresReview)
			require.Empty(t, w.executed)
		})
	}
}
