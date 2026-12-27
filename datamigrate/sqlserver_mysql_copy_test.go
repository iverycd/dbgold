package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/validation"
	"github.com/stretchr/testify/require"
)

type sqlServerStreamFixture struct {
	*contentTestReader
	scanned   []string
	block     string
	views     []source.ViewInfo
	requested []string
	comments  []source.CommentInfo
	keys      []source.IndexInfo
}

func (r *sqlServerStreamFixture) GetComments(context.Context) ([]source.CommentInfo, error) {
	return r.comments, nil
}
func (r *sqlServerStreamFixture) GetPrimaryKeys(context.Context) ([]source.IndexInfo, error) {
	return r.keys, nil
}

func (*sqlServerStreamFixture) DBType() string { return "sqlserver" }
func (*sqlServerStreamFixture) PartitionMetadata(context.Context, string) (*source.PartitionSpec, error) {
	return nil, nil
}
func (*sqlServerStreamFixture) PartitionRoots(context.Context) (map[string]string, error) {
	return nil, nil
}
func (*sqlServerStreamFixture) StreamPartitionRows(context.Context, string, int, func([]string, []string, [][]any) error) error {
	return errors.New("unexpected partition read")
}
func (*sqlServerStreamFixture) ReadPage(context.Context, string, []string, int64, int64) ([]string, []string, [][]any, error) {
	return nil, nil, nil, errors.New("unexpected OFFSET")
}
func (r *sqlServerStreamFixture) ValidateSQLServerMySQLValues(_ context.Context, name string, _ map[string]int64) error {
	if name == r.block {
		return errors.New("列 T 的小数秒无法按目标精度写入")
	}
	return nil
}
func (r *sqlServerStreamFixture) SQLServerMySQLViews(_ context.Context, names []string) ([]source.ViewInfo, error) {
	r.requested = slices.Clone(names)
	return r.views, nil
}
func (r *sqlServerStreamFixture) StreamSQLServerMySQLRows(ctx context.Context, name string, batch int, consume func([]string, []string, [][]any) error) error {
	r.scanned = append(r.scanned, name)
	var names, types []string
	for _, c := range r.ddl[name].Columns {
		names = append(names, c.Name)
		types = append(types, strings.ToUpper(c.DataType))
	}
	for rows := range slices.Chunk(r.rows[name], batch) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := consume(names, types, rows); err != nil {
			return err
		}
	}
	return nil
}

type mysqlStreamFixture struct {
	*contentTestWriter
	mu       sync.Mutex
	counts   int
	drift    bool
	failPage int
	copies   int
}

func (*mysqlStreamFixture) DBType() string           { return "mysql" }
func (*mysqlStreamFixture) Dialect() dialect.Dialect { return dialect.NewMySQL() }
func (w *mysqlStreamFixture) CountRows(ctx context.Context, table string) (int64, error) {
	w.counts++
	if w.drift && w.counts == 2 {
		return 999, nil
	}
	return w.contentTestWriter.CountRows(ctx, table)
}
func (w *mysqlStreamFixture) CopyData(ctx context.Context, table string, cols, types []string, rows [][]any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.copies++
	if w.failPage == w.copies {
		return errors.New("original driver failure")
	}
	return w.contentTestWriter.CopyData(ctx, table, cols, types, rows)
}
func streamFixture() (*sqlServerStreamFixture, *mysqlStreamFixture, *Migrator) {
	r, w, m := contentFixture()
	r.metadata.PrimaryKey, w.metadata.PrimaryKey = nil, nil
	r.pk = nil
	reader, writer := &sqlServerStreamFixture{contentTestReader: r}, &mysqlStreamFixture{contentTestWriter: w}
	cfg := m.cfg
	cfg.Mode, cfg.Filter, cfg.Content, cfg.TargetSchema = "include", "Users", "data_only", "dst"
	cfg.PageSize, cfg.IntraTableParallel = 1, 1
	return reader, writer, NewMigrator(reader, writer, m.job, cfg)
}
func TestSQLServerMySQLAppendPreservesOldRowsAndDuplicates(t *testing.T) {
	for _, which := range []string{"ok", "old", "new", "drift"} {
		t.Run(which, func(t *testing.T) {
			r, w, m := streamFixture()
			r.rows["Users"] = [][]any{{int64(1), "a\x00B "}, {int64(1), "a\x00B "}, {int64(2), ""}}
			w.rows["users"] = [][]any{{int64(0), "before"}}
			m.cfg.IntraTableParallel = 2
			switch which {
			case "old":
				w.afterCopy = func() { w.rows["users"][0][1] = "modified" }
			case "new":
				w.corrupt = true
			case "drift":
				w.drift = true
			}
			rep := m.Run(t.Context())
			if which == "drift" {
				require.True(t, rep.HasFailures())
				require.Empty(t, r.scanned)
				require.Zero(t, w.copies)
				require.Contains(t, rep.Data.Items[0].Error, "追加前行数已变化")
				return
			}
			require.Equal(t, []string{"Users"}, r.scanned, "%+v", rep)
			require.Equal(t, 3, w.copies)
			require.Equal(t, []TableRowCount{{Table: "users", Src: 3, Dst: 3, Match: true}}, rep.RowCounts)
			require.Equal(t, which != "ok", rep.HasFailures(), "%+v", rep)
			if which == "ok" {
				require.Equal(t, validation.StatusPassed, rep.DataValidation.Status)
				require.EqualValues(t, 3, rep.DataValidation.Tables[0].TargetRows)
			} else {
				require.Equal(t, validation.StatusMismatch, rep.DataValidation.Status)
			}
		})
	}
}
func TestSQLServerMySQLPartialCommitAndBlockedTable(t *testing.T) {
	r, w, m := streamFixture()
	m.cfg.Content, m.cfg.Filter, m.cfg.ValidateData = "both", "Users,Bad", false
	r.tables = append(r.tables, "Bad")
	r.block = "Bad"
	r.ddl["Bad"] = &source.TableDDLInfo{TableName: "Bad", Columns: []source.ColumnInfo{{Name: "T", DataType: "time", DateTimePrecision: 7}}}
	r.rows["Users"] = [][]any{{1, "first"}, {2, "bad"}, {3, "later"}}
	w.failPage = 2
	p := m.PreflightPartitions(t.Context())
	require.True(t, p.CanStart)
	require.False(t, p.Ready)
	require.Empty(t, w.created)
	rep := m.Run(t.Context())
	require.Len(t, w.created, 1, "%+v", rep)
	require.Equal(t, []string{"Users"}, r.scanned)
	require.Equal(t, 2, w.copies)
	require.Equal(t, [][]any{{1, "first"}}, w.rows["users"])
	require.True(t, rep.HasFailures())
	i := slices.IndexFunc(rep.Data.Items, func(item ObjectResult) bool { return item.Name == "Users" })
	require.NotEqual(t, -1, i, "%+v", rep.Data.Items)
	failed := rep.Data.Items[i]
	require.EqualValues(t, 1, failed.CommittedRows)
	require.EqualValues(t, 2, failed.FailedPage)
	require.Contains(t, failed.Error, "original driver failure")
	require.Contains(t, fmt.Sprint(rep.PartitionMigration.Issues), "小数秒")
}
func TestSQLServerMySQLExplicitViews(t *testing.T) {
	r, _, m := streamFixture()
	m.cfg.ViewNames = []string{"Good", "Bad", "Secret"}
	m.cfg.CaptureRepair = true
	r.views = []source.ViewInfo{
		{ViewName: "Good", Definition: "CREATE VIEW [dbo].[Good] AS SELECT TOP (10) [ID] FROM [dbo].[Users] WHERE [Text]=N'CaSe' ORDER BY [ID];"},
		{ViewName: "Bad", Definition: "SELECT TOP 10 PERCENT * FROM [dbo].[Users]"},
		{ViewName: "Secret", Unsupported: "已加密"},
	}
	p := m.PreflightPartitions(t.Context())
	require.True(t, p.CanStart, "%+v", p)
	require.False(t, p.Ready)
	require.Len(t, p.Issues, 2)
	rep, results := m.RunSelectedViews(t.Context())
	require.Equal(t, m.cfg.ViewNames, r.requested)
	require.Equal(t, 1, rep.Views.Success, "%+v", results)
	require.Equal(t, 2, rep.Views.Failed)
	require.NotNil(t, rep.RepairManifest)
	require.Len(t, rep.RepairManifest.Objects, 3)
	ddl := rep.RepairManifest.Objects[0].DDL
	require.Contains(t, ddl, "`dst`.`users`")
	require.Contains(t, ddl, "'CaSe'")
	require.Contains(t, ddl, "LIMIT 10")
	require.Empty(t, r.scanned)
}
func TestSQLServerMySQLRecoveryRejectsDriftBeforeTruncate(t *testing.T) {
	r, w, m := streamFixture()
	p := repair.RecoveryPreview{SourceTable: "Users", TargetTable: "users", SourceRows: 1, SourceColumns: r.ddl["Users"].Columns, ColumnMapping: map[string]string{"ID": "id", "Text": "text"}}
	r.ddl["Users"] = &source.TableDDLInfo{Columns: []source.ColumnInfo{{Name: "Different", DataType: "int"}}}
	var result repair.RecoveryResult
	err := recoverStreamRows(t.Context(), r.StreamSQLServerMySQLRows, w, m.cfg, p, true, nil, recoveryOps{}, &result)
	require.Error(t, err)
	require.Zero(t, result.CommittedRows)
	require.Zero(t, w.copies)
}

type sqlServerPartitionFixture struct{ *partitionFlowReader }

func (*sqlServerPartitionFixture) DBType() string { return "sqlserver" }

type mysqlPartitionFixture struct {
	*partitionFlowWriter
	calls int
	drift bool
}

func (*mysqlPartitionFixture) DBType() string           { return "mysql" }
func (*mysqlPartitionFixture) Dialect() dialect.Dialect { return dialect.NewMySQL() }
func (w *mysqlPartitionFixture) CountPartitionRows(ctx context.Context, table string, spec *source.PartitionSpec) (map[string]int64, error) {
	result, err := w.partitionFlowWriter.CountPartitionRows(ctx, table, spec)
	w.calls++
	if w.drift && w.calls == 2 {
		result["Dst.Low"]++
		result["Dst.High"]--
	}
	return result, err
}
func TestSQLServerMySQLPartitionBaselineAndCommitted(t *testing.T) {
	for _, drift := range []bool{false, true} {
		t.Run(fmt.Sprint(drift), func(t *testing.T) {
			m, r, w := newPartitionFlow(t, "Root")
			r.specs["Root"] = partitionFlowSpec()
			w.profile.Product, w.profile.Version, w.profile.Schema = "mysql", "8.0.41", "Dst"
			w.profile.Features["postgres_declarative"] = false
			w.profile.Features["inline_mysql"] = true
			w.profile.Features["row_movement"] = true
			w.counts["Root"] = map[string]int64{"Dst.Low": 1, "Dst.High": 2}
			m.reader, m.writer = &sqlServerPartitionFixture{r}, &mysqlPartitionFixture{partitionFlowWriter: w, drift: drift}
			m.cfg.Content, m.cfg.Mode, m.cfg.Filter, m.cfg.TargetDBType = "data_only", "include", "Root", "mysql"
			rep := m.Run(t.Context())
			if drift {
				require.True(t, rep.HasFailures())
				require.Empty(t, r.streamed)
				require.Contains(t, rep.Data.Items[0].Error, "追加前行数")
				return
			}
			require.False(t, rep.HasFailures(), "%+v", rep)
			require.Equal(t, []TableRowCount{{Table: "Root", Src: 2, Dst: 2, Match: true}}, rep.RowCounts)
			require.Equal(t, []string{"Root"}, r.streamed)
			plan := m.partitionState.tables["Root"]
			require.EqualValues(t, 2, plan.committed)
			plan.committed, plan.rowCheck = 1, nil
			check := m.readPartitionRowCounts(t.Context(), plan)
			require.False(t, check.count.Match)
			require.Contains(t, check.mismatch, "已提交=1")
		})
	}
}

func TestSQLServerMySQLViewsOnlyStripSelectedSourceSchema(t *testing.T) {
	_, _, m := streamFixture()
	m.dmSourceSchema = "Sales"
	m.cfg.StripViewSchemas = []string{"dbo"}
	v := source.ViewInfo{ViewName: "V", Definition: "CREATE VIEW [Sales].[V] AS SELECT [ID] FROM [Sales].[Users]"}
	out, err := m.prepareSQLServerMySQLView(v)
	require.NoError(t, err)
	require.Contains(t, out.Definition, "`dst`.`users`")
	v.Definition = "CREATE VIEW [Sales].[V] AS SELECT [ID] FROM [dbo].[Users]"
	_, err = m.prepareSQLServerMySQLView(v)
	require.ErrorContains(t, err, "schema")
}
