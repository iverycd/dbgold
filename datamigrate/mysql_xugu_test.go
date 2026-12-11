package datamigrate

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

// Use the real Xugu mapping and DDL while recording every target mutation.
type xuguRecordingWriter struct {
	*partialMigrationWriter
	prepare target.XuguWriter
	counts  map[string]int64
}

func (w *xuguRecordingWriter) PrepareMySQLXugu(ctx context.Context, info *source.TableDDLInfo, name dialect.NameFunc, _ bool) error {
	return w.prepare.PrepareMySQLXugu(ctx, info, name, false)
}
func (w *xuguRecordingWriter) Dialect() dialect.Dialect { return dialect.NewXugu() }
func (w *xuguRecordingWriter) CopyData(ctx context.Context, t string, cols, types []string, rows [][]any) error {
	if w.failStage == "data" && t == "broken" {
		return w.failure
	}
	w.counts[t] += int64(len(rows))
	return w.partialMigrationWriter.CopyData(ctx, t, cols, types, rows)
}
func (w *xuguRecordingWriter) CountRows(ctx context.Context, t string) (int64, error) {
	return w.counts[t], nil
}

func TestMySQLXuguContinuesAfterTableFailure(t *testing.T) {
	for _, first := range []bool{true, false} {
		for _, stage := range []string{"metadata", "type", "drop", "create"} {
			r, partial, m := partialMigrationFixture("mysql", "xugu", stage, first)
			w := &xuguRecordingWriter{partialMigrationWriter: partial, counts: map[string]int64{}}
			m.writer = w
			if stage == "type" {
				r.ddl["Broken"].Columns[0].DataType = "geometry"
			}
			r.views = []source.ViewInfo{
				{ViewName: "ZChild", Definition: "SELECT Id FROM BrokenView"},
				{ViewName: "GoodView", Definition: "SELECT Id FROM Z"},
				{ViewName: "BrokenView", Definition: "SELECT Id FROM Broken"},
			}
			m.cfg.CaptureRepair = true
			report := m.Run(t.Context())
			require.Equal(t, 1, report.Tables.Failed, "%v %+v", stage, report.Tables)
			require.Equal(t, 2, report.Tables.Success)
			require.ElementsMatch(t, []string{"a", "z"}, w.copied)
			require.Equal(t, 2, report.Data.Success)
			require.Equal(t, 1, report.Views.Success, "%+v", report.Views)
			require.Equal(t, 2, report.Views.Failed)
			require.Equal(t, 1, report.Constraints.Success)
			require.Equal(t, 1, report.Constraints.Failed)
			require.Empty(t, w.sequences)
			if stage == "type" || stage == "metadata" {
				for _, s := range w.attempts {
					require.NotContains(t, s, `"broken"`)
				}
			}
		}
	}
}

func TestMySQLXuguViewConversion(t *testing.T) {
	r, w, m := partialMigrationFixture("mysql", "xugu", "", false)
	m.writer = &xuguRecordingWriter{partialMigrationWriter: w}
	r.ddl["A"].Columns[0].DataType = "tinyint"
	m.dmSourceSchema = "MixedDB"
	m.cfg.TargetSchema = "Dst"
	sql := "SELECT a.Id AS MixedID, SUM(IF(a.Id>0,IFNULL(b.Id,0),0)) AS Total FROM MixedDB.A AS a LEFT JOIN MixedDB.Z AS b ON a.Id=b.Id GROUP BY a.Id UNION ALL SELECT a.Id, 0 FROM MixedDB.A AS a"
	v, err := m.prepareView(t.Context(), source.ViewInfo{ViewName: "OrderView", Definition: sql})
	require.NoError(t, err)
	for _, fragment := range []string{`"Dst"."a"`, `"Dst"."z"`, `AS "mixedid"`, "CASE WHEN", "COALESCE", "LEFT JOIN", "GROUP BY", "UNION ALL"} {
		require.Contains(t, v.Definition, fragment)
	}
	for _, s := range []string{"SELECT IF(Id,1,0) FROM A", "SELECT IF(1,2,3) FROM A", "SELECT Id FROM A WHERE Id IN (SELECT Id FROM Z)"} {
		_, err = m.prepareView(t.Context(), source.ViewInfo{Definition: s})
		require.NoError(t, err)
	}
	literal, err := m.prepareView(t.Context(), source.ViewInfo{Definition: "SELECT 'a\\\\b' AS path"})
	require.NoError(t, err)
	require.Contains(t, literal.Definition, "q'[a\\b]'")
	for _, s := range []string{"SELECT UnknownFn(Id) FROM A", "SELECT Id FROM OtherDB.A", "SELECT GROUP_CONCAT(Id) FROM A"} {
		_, err = m.prepareView(t.Context(), source.ViewInfo{Definition: s})
		require.Error(t, err)
	}
	r.views = []source.ViewInfo{{ViewName: "B", Definition: "SELECT * FROM Bad"}, {ViewName: "Bad", Definition: "SELECT UnknownFn(Id) FROM A"}, {ViewName: "Ok", Definition: "SELECT 'Keep '' Text' AS Txt FROM A"}}
	m.cfg.CaptureRepair = true
	m.cfg.ViewNames = []string{"B", "Bad", "Ok"}
	report, _ := m.RunSelectedViews(t.Context())
	require.Equal(t, 1, report.Views.Success)
	require.Equal(t, 2, report.Views.Failed)
	for _, item := range report.Views.Items {
		if strings.EqualFold(item.SourceName, "bad") {
			require.Equal(t, r.views[1].Definition, item.SourceDDL)
		}
	}
}

func TestMySQLXuguSelectedViewsStripConvertUsingUTF8MB4(t *testing.T) {
	r, w, m := partialMigrationFixture("mysql", "xugu", "", false)
	m.writer = &xuguRecordingWriter{partialMigrationWriter: w}
	m.dmSourceSchema = "MixedDB"
	m.cfg.TargetSchema = "Dst"
	m.cfg.CaptureRepair = true
	const definition = `SELECT CONVERT((convert(IFNULL(LeftAccount.KeyGuid, 'none') USING UTF8MB4)) USING utf8mb4) AS LinkGuid,
		'leave CONVERT(v USING utf8mb4)' AS Marker
		FROM MixedDB.A AS LeftAccount
		LEFT JOIN MixedDB.Z ON CONVERT(LeftAccount.KeyGuid USING utf8mb4) = CONVERT(MixedDB.Z.KeyGuid USING utf8mb4)
		WHERE CONVERT(LeftAccount.KeyGuid USING utf8mb4) = CONVERT('保''留' USING UTF8MB4)`
	r.views = []source.ViewInfo{
		{ViewName: "Dependent", Definition: `SELECT LinkGuid FROM DepositRefund`},
		{ViewName: "DepositRefund", Definition: definition},
		{ViewName: "Unsupported", Definition: `SELECT CONVERT(KeyGuid USING latin1) AS LinkGuid FROM A`},
	}
	m.cfg.ViewNames = []string{"Dependent", "DepositRefund", "Unsupported"}
	report, results := m.RunSelectedViews(t.Context())
	require.Equal(t, 2, report.Views.Success, "%+v", results)
	require.Equal(t, 1, report.Views.Failed)
	require.Len(t, report.Views.Items, 1)
	require.Equal(t, "unsupported", report.Views.Items[0].Stage)
	require.Equal(t, r.views[2].Definition, report.Views.Items[0].SourceDDL)
	require.Empty(t, report.Views.Items[0].DDL)
	require.Len(t, w.views, 2)
	require.Equal(t, "depositrefund", w.views[0].ViewName)
	require.Equal(t, "dependent", w.views[1].ViewName)
	require.Contains(t, w.views[1].Definition, `FROM "Dst"."depositrefund"`)
	for _, result := range results {
		if result.SourceName != "DepositRefund" {
			continue
		}
		for _, fragment := range []string{
			`CREATE OR REPLACE VIEW "Dst"."depositrefund"`, `(((COALESCE("LeftAccount"."keyguid", 'none')))) AS "linkguid"`,
			`FROM "Dst"."a" AS "LeftAccount"`, `LEFT JOIN "Dst"."z"`,
			`"LeftAccount"."keyguid"`, `"Dst"."z"."keyguid"`, `WHERE`, `'保''留'`,
			`'leave CONVERT(v USING utf8mb4)'`,
		} {
			require.Contains(t, result.DDL, fragment)
		}
		require.Equal(t, 1, strings.Count(strings.ToUpper(result.DDL), "USING UTF8MB4"))
		return
	}
	t.Fatal("missing target DDL for DepositRefund")
}

func TestMySQLXuguViewRejectsOtherConvertForms(t *testing.T) {
	_, w, m := partialMigrationFixture("mysql", "xugu", "", false)
	m.writer = &xuguRecordingWriter{partialMigrationWriter: w}
	for _, tc := range []struct {
		name, expression string
	}{
		{"other charset", `CONVERT('plain' USING latin1)`},
		{"type cast", `CONVERT('42', SIGNED)`},
		{"generic function", "`convert`('plain', 'utf8mb4')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := m.prepareView(t.Context(), source.ViewInfo{Definition: "SELECT " + tc.expression + " AS V FROM A"})
			require.Error(t, err)
		})
	}
}

type mysqlXuguRoutineTestReader struct {
	*partialMigrationReader
	functions      []string
	functionReads  int
	procedureReads int
}

func (r *mysqlXuguRoutineTestReader) ListFunctionNames(context.Context) ([]string, error) {
	r.functionReads++
	return r.functions, nil
}

func (r *mysqlXuguRoutineTestReader) ListProcedureNames(context.Context) ([]string, error) {
	r.procedureReads++
	return []string{"AutoMarkCount"}, nil
}

type mysqlXuguRoutineTestWriter struct {
	*xuguRecordingWriter
	inventory target.CompatibilityRoutineNames
}

func (w *mysqlXuguRoutineTestWriter) EnsureCompatibilityFunctions(_ context.Context, names target.CompatibilityRoutineNames) (*target.CompatibilityFunctionsReport, error) {
	w.inventory = names
	return &target.CompatibilityFunctionsReport{}, nil
}

func TestMySQLXuguSelectedViewsShareScopedRoutineInventoryWithRepair(t *testing.T) {
	reader, writer, m := partialMigrationFixture("mysql", "xugu", "", false)
	r := &mysqlXuguRoutineTestReader{partialMigrationReader: reader, functions: []string{"GeT_UuId"}}
	w := &mysqlXuguRoutineTestWriter{xuguRecordingWriter: &xuguRecordingWriter{partialMigrationWriter: writer}}
	m.reader, m.writer = r, w
	m.dmSourceSchema = "Source"
	m.cfg.TargetSchema = `Dst"Scope`
	m.cfg.CaptureRepair = true
	m.cfg.StripViewSchemas = []string{"External"}
	r.views = []source.ViewInfo{
		{ViewName: "Local", Definition: "SELECT `Get_UUID`()"},
		{ViewName: "Selected", Definition: "SELECT IFNULL(`Source`.`Get_UUID`(), `Get_UUID`())"},
		{ViewName: "External", Definition: "SELECT `External`.`Get_UUID`()"},
	}
	m.cfg.ViewNames = []string{"Selected", "External"}
	report, results := m.RunSelectedViews(t.Context())
	require.NotNil(t, report.CompatibilityFunctions)
	require.Equal(t, 1, r.functionReads)
	require.Equal(t, 1, r.procedureReads)
	require.Equal(t, r.functions, w.inventory.Functions)
	require.Equal(t, []string{"AutoMarkCount"}, w.inventory.Procedures)
	require.Len(t, results, 2)
	require.Equal(t, 1, report.Views.Success)
	require.Equal(t, 1, report.Views.Failed)
	require.Equal(t, "External", report.Views.Items[0].SourceName)
	require.Len(t, w.views, 1)
	require.Contains(t, w.views[0].Definition, `COALESCE("Dst""Scope"."get_uuid"(), "Dst""Scope"."get_uuid"())`)

	r.functions = nil
	results = m.MigrateViews(t.Context(), []string{"Selected"})
	require.Equal(t, 2, r.functionReads)
	require.Equal(t, 2, r.procedureReads)
	require.Len(t, results, 1)
	require.Contains(t, results[0].Error, "Get_UUID")
	require.Len(t, w.views, 1)
}

type xuguCountFixture struct{ *partialMigrationReader }

type xuguPartitionPreflightReader struct {
	*partialMigrationReader
	rootCalls           int
	batchCalls          int
	valueScans          int
	pageReads           int
	pkReads             int
	indexReads          int
	fkReads             int
	prepared            []string
	specs               map[string]*source.PartitionSpec
	onPrepare           func()
	readForeignKeys     func(context.Context) ([]source.FKInfo, error)
	duplicateIdentities func(*source.TableDDLInfo) ([]string, error)
	numericCheck        func(string, []source.MySQLXuguNumericLimit) error
}

func (r *xuguPartitionPreflightReader) PartitionRoots(context.Context) (map[string]string, error) {
	r.rootCalls++
	return nil, nil
}

func (r *xuguPartitionPreflightReader) PartitionMetadata(_ context.Context, table string) (*source.PartitionSpec, error) {
	return source.ClonePartitionSpec(r.specs[table]), nil
}

func (*xuguPartitionPreflightReader) StreamPartitionRows(context.Context, string, int, func([]string, []string, [][]interface{}) error) error {
	return fmt.Errorf("预检不应读取分区数据")
}

func (r *xuguPartitionPreflightReader) NonPartitionedTables(_ context.Context, tables []string) (map[string]bool, error) {
	r.batchCalls++
	ordinary := make(map[string]bool, len(tables))
	for _, name := range tables {
		ordinary[name] = r.specs[name] == nil
	}
	return ordinary, nil
}

func (r *xuguPartitionPreflightReader) GetPrimaryKeys(ctx context.Context) ([]source.IndexInfo, error) {
	r.pkReads++
	return r.partialMigrationReader.GetPrimaryKeys(ctx)
}

func (r *xuguPartitionPreflightReader) GetIndexes(ctx context.Context) ([]source.IndexInfo, error) {
	r.indexReads++
	return r.partialMigrationReader.GetIndexes(ctx)
}

func (r *xuguPartitionPreflightReader) GetForeignKeys(ctx context.Context) ([]source.FKInfo, error) {
	r.fkReads++
	if r.readForeignKeys != nil {
		return r.readForeignKeys(ctx)
	}
	return r.partialMigrationReader.GetForeignKeys(ctx)
}

func (r *xuguPartitionPreflightReader) ReadPage(ctx context.Context, table string, keys []string, offset, limit int64) ([]string, []string, [][]any, error) {
	r.pageReads++
	return r.partialMigrationReader.ReadPage(ctx, table, keys, offset, limit)
}

// The old optional interface is deliberately implemented only in this fixture.
func (r *xuguPartitionPreflightReader) CheckXuguValues(context.Context, *source.TableDDLInfo) error {
	r.valueScans++
	return fmt.Errorf("预检不应扫描源表数据")
}

func (r *xuguPartitionPreflightReader) PrepareMySQLXuguRead(info *source.TableDDLInfo) {
	r.prepared = append(r.prepared, info.TableName)
	if r.onPrepare != nil {
		r.onPrepare()
	}
}

func (r *xuguPartitionPreflightReader) MySQLXuguDuplicateIdentityColumns(_ context.Context, info *source.TableDDLInfo) ([]string, error) {
	if r.duplicateIdentities != nil {
		return r.duplicateIdentities(info)
	}
	return nil, nil
}

func (r *xuguPartitionPreflightReader) ValidateMySQLXuguNumericData(_ context.Context, table string, limits []source.MySQLXuguNumericLimit) error {
	if r.numericCheck != nil {
		return r.numericCheck(table, limits)
	}
	return nil
}

func newXuguPartitionPreflightFixture(blockedTables ...string) (*xuguPartitionPreflightReader, *xuguRecordingWriter, *Migrator) {
	r, partial, m := partialMigrationFixture("mysql", "xugu", "", false)
	reader := &xuguPartitionPreflightReader{partialMigrationReader: r}
	for _, table := range blockedTables {
		r.ddl[table].Columns[0].DataType = "geometry"
	}
	writer := &xuguRecordingWriter{partialMigrationWriter: partial, counts: map[string]int64{}}
	m.reader, m.writer = reader, writer
	return reader, writer, m
}

func requireNoXuguTargetWrites(t *testing.T, w *xuguRecordingWriter) {
	t.Helper()
	require.Empty(t, w.attempts)
	require.Empty(t, w.copied)
	require.Empty(t, w.indexes)
	require.Empty(t, w.fks)
	require.Empty(t, w.views)
	require.Empty(t, w.comments)
	require.Empty(t, w.sequences)
}

func TestMySQLXuguRunReportsPreflightProgressAndSkipsBlockedTable(t *testing.T) {
	r, w, m := newXuguPartitionPreflightFixture("Broken")
	report := m.Run(t.Context())
	require.Equal(t, 1, r.rootCalls)
	require.Equal(t, 1, r.batchCalls)
	require.Zero(t, r.valueScans)
	require.Equal(t, 3, report.Tables.Total)
	require.Equal(t, 2, report.Tables.Success)
	require.Equal(t, 1, report.Tables.Failed)
	require.Len(t, report.Tables.Items, 1)
	require.Equal(t, "Broken", report.Tables.Items[0].Name)
	require.Equal(t, "preflight", report.Tables.Items[0].Stage)
	require.Contains(t, report.Tables.Items[0].Error, "geometry")
	require.Len(t, w.created, 2)
	require.NotContains(t, strings.Join(w.attempts, "\n"), `"broken"`)
	require.ElementsMatch(t, []string{"a", "z"}, w.copied)
	logs := strings.Join(drainLogs(m.job), "\n")
	checking := strings.Index(logs, "正在检查迁移条件")
	structureCheck := strings.Index(logs, "检查表结构与写入映射")
	preparationDone := strings.Index(logs, "准备阶段完成，总耗时")
	execution := strings.Index(logs, "Phase 1: 创建表结构")
	require.GreaterOrEqual(t, checking, 0, logs)
	require.Greater(t, structureCheck, checking, logs)
	require.Greater(t, preparationDone, structureCheck, logs)
	require.ElementsMatch(t, []string{"A", "Z"}, r.prepared)
	require.Positive(t, r.pageReads)
	require.Greater(t, execution, preparationDone, logs)
}

func TestMySQLXuguRunReusesForeignKeyMetadata(t *testing.T) {
	for _, tc := range []struct {
		name      string
		empty     bool
		firstFail bool
	}{
		{name: "empty catalog", empty: true},
		{name: "foreign keys"},
		{name: "first read fails", firstFail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, w, m := newXuguPartitionPreflightFixture()
			m.cfg.Content, m.cfg.CaptureRepair = "schema_only", true
			r.views = nil
			originalForeignKeys := r.foreign
			if tc.empty {
				r.foreign = nil
			}
			if tc.firstFail {
				r.readForeignKeys = func(ctx context.Context) ([]source.FKInfo, error) {
					if r.fkReads == 1 {
						return nil, fmt.Errorf("temporary source catalog error")
					}
					return r.partialMigrationReader.GetForeignKeys(ctx)
				}
			}

			preparedCount := -1
			m.cfg.RepairSink = func(manifest RepairManifest) error {
				if preparedCount == -1 {
					preparedCount = 0
					for _, object := range manifest.Objects {
						if object.Kind == "foreign_key" {
							preparedCount++
						}
					}
				}
				return nil
			}
			report := m.Run(t.Context())
			expectedReads, expectedPrepared := 1, len(r.foreign)
			if tc.firstFail {
				expectedReads, expectedPrepared = 2, 0
			}
			require.Equal(t, expectedReads, r.fkReads)
			require.Equal(t, expectedPrepared, preparedCount)
			require.Equal(t, len(r.foreign), report.Constraints.Success)
			require.Zero(t, report.Constraints.Failed)
			require.Len(t, w.fks, len(r.foreign))

			// Change the source catalog and reuse the Migrator for another run.
			r.foreign = nil
			if tc.empty {
				r.foreign = originalForeignKeys
			}
			preparedCount, w.fks = -1, nil
			report = m.Run(t.Context())
			require.Equal(t, expectedReads+1, r.fkReads)
			require.Equal(t, len(r.foreign), preparedCount)
			require.Equal(t, len(r.foreign), report.Constraints.Success)
			require.Zero(t, report.Constraints.Failed)
			require.Len(t, w.fks, len(r.foreign))
			if tc.firstFail {
				require.Contains(t, strings.Join(drainLogs(m.job), "\n"), "收集外键失败: temporary source catalog error")
			}
		})
	}
}

func TestMySQLXuguForeignKeyCacheProtectsMetadataAndHonorsCancellation(t *testing.T) {
	r, w, m := newXuguPartitionPreflightFixture()
	m.cfg.Content, m.cfg.CaptureRepair = "schema_only", true
	r.views = nil
	var runCtx context.Context
	r.readForeignKeys = func(ctx context.Context) ([]source.FKInfo, error) {
		runCtx = ctx
		return r.partialMigrationReader.GetForeignKeys(ctx)
	}
	checked := false
	m.cfg.RepairSink = func(RepairManifest) error {
		if checked {
			return nil
		}
		checked = true
		require.NotNil(t, runCtx)
		ctx, cancel := context.WithCancel(runCtx)
		cancel()
		_, err := m.sourceForeignKeys(ctx)
		require.ErrorIs(t, err, context.Canceled)

		fks, err := m.sourceForeignKeys(runCtx)
		require.NoError(t, err)
		require.NotEmpty(t, fks)
		fks[0].Columns[0] = "changed_column"
		fks[0].RefColumns[0] = "changed_reference"
		fks[0].TableName = "changed_table"
		return nil
	}

	report := m.Run(t.Context())
	require.True(t, checked)
	require.Equal(t, 1, r.fkReads)
	require.Equal(t, len(r.foreign), report.Constraints.Success)
	require.Len(t, w.fks, len(r.foreign))
	require.Equal(t, "z", w.fks[0].TableName)
	require.Equal(t, []string{"id"}, w.fks[0].Columns)
	require.Equal(t, []string{"id"}, w.fks[0].RefColumns)
	require.Equal(t, []string{"Id"}, r.foreign[0].Columns)
	require.Equal(t, []string{"Id"}, r.foreign[0].RefColumns)
}

func TestMySQLXuguIdentityPreflight(t *testing.T) {
	for _, content := range []string{"both", "schema_only"} {
		t.Run(content, func(t *testing.T) {
			r, w, m := newXuguPartitionPreflightFixture()
			m.reader = &xuguCopyPageReader{xuguPartitionPreflightReader: r}
			m.cfg.Content, m.cfg.CaptureRepair = content, true
			r.views, r.foreign, r.primary = nil, nil, nil
			delete(r.pk, "Broken")
			r.rows["Broken"] = [][]any{{10}, {10}}
			r.ddl["A"].Columns[0] = source.ColumnInfo{Name: "Id", DataType: "bigint", Extra: "auto_increment", XuguIdentityNext: "900"}
			r.ddl["Broken"].Columns[0] = source.ColumnInfo{Name: "Id", DataType: "bigint", Extra: "auto_increment", XuguIdentityNext: "901"}
			var probes []string
			r.duplicateIdentities = func(info *source.TableDDLInfo) ([]string, error) {
				probes = append(probes, info.TableName)
				if info.TableName == "Broken" {
					return []string{"Id"}, nil
				}
				return nil, nil
			}

			p := m.PreflightPartitions(t.Context())
			require.True(t, p.Ready)
			require.True(t, p.CanStart)
			require.Len(t, p.Issues, 1)
			issue := p.Issues[0]
			require.Equal(t, "warning", issue.Severity)
			require.Equal(t, "Broken", issue.Object.Name)
			require.Contains(t, issue.Reason, "Id")
			require.Contains(t, issue.Reason, "重复")
			requireNoXuguTargetWrites(t, w)
			require.ElementsMatch(t, []string{"A", "Broken"}, probes)
			probes = nil

			report := m.Run(t.Context())
			require.False(t, report.HasFailures(), "%+v", report)
			require.ElementsMatch(t, []string{"A", "Broken"}, probes)
			require.Equal(t, 3, report.Tables.Success)
			require.Len(t, report.Warnings, 1)
			warning := report.Warnings[0]
			require.Equal(t, "Broken", warning.Table)
			require.Equal(t, "Id", warning.Column)
			require.Contains(t, warning.Reason, "重复")
			require.Equal(t, 1, strings.Count(strings.Join(drainLogs(m.job), "\n"), issue.Reason))

			statements := strings.Join(w.attempts, "\n")
			require.Contains(t, statements, `"id" BIGINT IDENTITY(900,1)`)
			require.Contains(t, statements, "\"broken\" (\n  \"id\" BIGINT NOT NULL\n)")
			require.Equal(t, "auto_increment", r.ddl["Broken"].Columns[0].Extra)
			require.NotNil(t, report.RepairManifest)
			var tableSeen, indexSeen bool
			for _, object := range report.RepairManifest.Objects {
				if object.SourceTable != "Broken" {
					continue
				}
				switch object.Kind {
				case "table":
					tableSeen = true
					require.Contains(t, object.DDL, `"id" BIGINT NOT NULL`)
					require.NotContains(t, object.DDL, "IDENTITY")
					require.Equal(t, "auto_increment", object.SourceColumns[0].Extra)
					require.NotContains(t, object.Columns[0].Extra, "auto_increment")
				case "index":
					indexSeen = true
					require.Contains(t, object.DDL, "CREATE INDEX")
					require.Equal(t, "succeeded", object.Status)
				}
			}
			require.True(t, tableSeen && indexSeen)
			if content == "both" {
				require.Equal(t, 3, report.Data.Success)
				require.EqualValues(t, 2, w.counts["broken"])
			} else {
				require.Empty(t, w.copied)
			}
		})
	}
}

func TestMySQLXuguIdentityPreflightErrors(t *testing.T) {
	for _, tc := range []struct {
		name, seed, reason string
		probeErr           error
	}{
		{"probe failed", "901", "历史值不可见", fmt.Errorf("历史值不可见")},
		{"seed out of range", "9223372036854775808", "超出虚谷自增范围", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, w, m := newXuguPartitionPreflightFixture()
			r.views, r.foreign = nil, nil
			r.ddl["Broken"].Columns[0] = source.ColumnInfo{Name: "Id", DataType: "bigint", Extra: "auto_increment", XuguIdentityNext: tc.seed}
			r.duplicateIdentities = func(*source.TableDDLInfo) ([]string, error) { return nil, tc.probeErr }
			report := m.Run(t.Context())
			require.Len(t, report.Tables.Items, 1)
			failure := report.Tables.Items[0]
			require.Equal(t, "Broken", failure.Name)
			require.Equal(t, "preflight", failure.Stage)
			require.Contains(t, failure.Error, tc.reason)
			require.Empty(t, report.Warnings)
			require.NotContains(t, strings.Join(w.attempts, "\n"), `"broken"`)
			require.ElementsMatch(t, []string{"a", "z"}, w.copied)
		})
	}
}

func TestMySQLXuguDuplicateIdentityPartitionPlan(t *testing.T) {
	r, recording, m := newXuguPartitionPreflightFixture()
	reader := &xuguCopyPageReader{xuguPartitionPreflightReader: r}
	writer := &xuguCopyPageWriter{xuguPartitionPreflightWriter: &xuguPartitionPreflightWriter{xuguRecordingWriter: recording}, limit: 100}
	m.reader, m.writer = reader, writer
	m.cfg.Mode, m.cfg.Filter, m.cfg.CaptureRepair = "include", "A", true
	r.foreign, r.views, r.primary = nil, nil, nil
	delete(r.pk, "A")
	r.specs = map[string]*source.PartitionSpec{"A": partitionFlowSpec()}
	writer.actual = func() *source.PartitionSpec { return m.partitionState.tables["A"].Plan.Target }
	r.ddl["A"].Columns[0] = source.ColumnInfo{Name: "Id", DataType: "bigint", Extra: "auto_increment", XuguIdentityNext: "40"}
	r.rows["A"] = [][]any{{1}, {1}, {15}}
	r.duplicateIdentities = func(*source.TableDDLInfo) ([]string, error) { return []string{"Id"}, nil }

	p := m.PreflightPartitions(t.Context())
	require.True(t, p.Ready, "%+v", p.Issues)
	require.Len(t, p.Tables, 1)
	require.NotNil(t, p.Tables[0].Plan)
	planned := dialect.JoinSQL(p.Tables[0].Plan.Statements)
	require.Contains(t, planned, `"id" BIGINT NOT NULL`)
	require.Contains(t, planned, "PARTITION BY")
	require.NotContains(t, planned, "IDENTITY")
	requireNoXuguTargetWrites(t, recording)

	report := m.Run(t.Context())
	require.False(t, report.HasFailures(), "%+v", report)
	for _, statement := range p.Tables[0].Plan.Statements {
		require.Contains(t, writer.attempts, statement.SQL)
	}
	require.Len(t, report.RowCounts, 1)
	require.True(t, report.RowCounts[0].Match)
	require.EqualValues(t, 3, report.RowCounts[0].Dst)
	require.Len(t, report.Warnings, 1)
}

type xuguExistingIdentityFixture struct {
	*xuguPartitionPreflightWriter
	identity bool
}

func (w *xuguExistingIdentityFixture) PrepareMySQLXugu(ctx context.Context, info *source.TableDDLInfo, name dialect.NameFunc, existing bool) error {
	if !existing {
		return fmt.Errorf("仅数据追加应核对现有表")
	}
	if strings.Contains(info.Columns[0].Extra, "auto_increment") != w.identity {
		return fmt.Errorf("自增属性不一致")
	}
	return w.xuguRecordingWriter.PrepareMySQLXugu(ctx, info, name, existing)
}

func TestMySQLXuguDuplicateIdentityAppend(t *testing.T) {
	for _, identity := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing identity=%t", identity), func(t *testing.T) {
			r, recording, m := newXuguPartitionPreflightFixture()
			m.reader = &xuguCopyPageReader{xuguPartitionPreflightReader: r}
			m.writer = &xuguExistingIdentityFixture{xuguPartitionPreflightWriter: &xuguPartitionPreflightWriter{
				xuguRecordingWriter: recording, actual: func() *source.PartitionSpec { return nil },
			}, identity: identity}
			m.cfg.Mode, m.cfg.Filter, m.cfg.Content = "include", "A", "data_only"
			r.views, r.foreign = nil, nil
			r.rows["A"] = [][]any{{10}, {10}}
			recording.counts["a"] = 5
			r.ddl["A"].Columns[0] = source.ColumnInfo{Name: "Id", DataType: "bigint", Extra: "auto_increment", XuguIdentityNext: "11"}
			r.duplicateIdentities = func(*source.TableDDLInfo) ([]string, error) { return []string{"Id"}, nil }

			report := m.Run(t.Context())
			require.Empty(t, recording.attempts)
			if identity {
				require.True(t, report.HasFailures())
				require.Empty(t, recording.copied)
				require.EqualValues(t, 5, recording.counts["a"])
				return
			}
			require.False(t, report.HasFailures(), "%+v", report)
			require.Equal(t, 1, report.Data.Success)
			require.Len(t, report.RowCounts, 1)
			require.True(t, report.RowCounts[0].Match)
			require.EqualValues(t, 2, report.RowCounts[0].Dst)
			require.EqualValues(t, 7, recording.counts["a"])
		})
	}
}

func TestMySQLXuguNumericPreflight(t *testing.T) {
	for _, content := range []string{"both", "schema_only", "data_only"} {
		t.Run(content, func(t *testing.T) {
			r, w, m := newXuguPartitionPreflightFixture()
			m.cfg.Content = content
			r.views, r.foreign = nil, nil
			r.ddl["A"].Columns[0] = source.ColumnInfo{Name: "Id", DataType: "decimal", FormattedType: "decimal(65,30)", Precision: 65, Scale: 30}
			r.ddl["Broken"].Columns[0] = source.ColumnInfo{Name: "Id", DataType: "bigint", FormattedType: "bigint unsigned"}
			if content == "data_only" {
				m.writer = &xuguPartitionPreflightWriter{xuguRecordingWriter: w, actual: func() *source.PartitionSpec { return nil }}
			}
			var checked []string
			r.numericCheck = func(table string, limits []source.MySQLXuguNumericLimit) error {
				requireNoXuguTargetWrites(t, w)
				checked = append(checked, table)
				require.Len(t, limits, 1)
				limit := limits[0]
				require.Equal(t, "Id", limit.Column)
				if table == "A" {
					require.EqualValues(t, 8, limit.IntegerDigits)
					require.Equal(t, "NUMERIC(38,30)", limit.TargetType)
					return nil
				}
				require.Equal(t, "Broken", table)
				require.True(t, limit.UnsignedBigInt)
				require.Equal(t, "BIGINT", limit.TargetType)
				return fmt.Errorf("列 Id 超出 BIGINT 范围")
			}
			report := m.Run(t.Context())
			statements := strings.Join(w.attempts, "\n")
			if content == "schema_only" {
				require.False(t, report.HasFailures(), "%+v", report)
				require.Empty(t, checked)
				require.Empty(t, w.copied)
				require.Contains(t, statements, `"id" NUMERIC(38,30)`)
				require.Contains(t, statements, `"id" BIGINT`)
				return
			}
			require.ElementsMatch(t, []string{"A", "Broken"}, checked)
			require.Len(t, report.Tables.Items, 1)
			require.Equal(t, "Broken", report.Tables.Items[0].Name)
			require.Equal(t, "preflight", report.Tables.Items[0].Stage)
			require.Contains(t, report.Tables.Items[0].Error, "超出 BIGINT 范围")
			require.Equal(t, 2, report.Data.Success)
			require.Zero(t, report.Data.Failed)
			require.ElementsMatch(t, []string{"a", "z"}, w.copied)
			if content == "data_only" {
				require.Empty(t, statements)
			} else {
				require.Contains(t, statements, `"id" NUMERIC(38,30)`)
				require.NotContains(t, statements, `"broken"`)
			}
		})
	}
}

func TestMySQLXuguRunDoesNotWriteWithoutReadyTables(t *testing.T) {
	t.Run("all blocked", func(t *testing.T) {
		r, w, m := newXuguPartitionPreflightFixture("A", "Broken", "Z")
		report := m.Run(t.Context())
		require.Zero(t, r.valueScans)
		requireNoXuguTargetWrites(t, w)
		require.True(t, report.HasFailures())
		require.Equal(t, 3, report.Tables.Total)
		require.Equal(t, 3, report.Tables.Failed)
		require.Len(t, report.Tables.Items, 3)
		var names []string
		for _, item := range report.Tables.Items {
			names = append(names, item.Name)
			require.Equal(t, "preflight", item.Stage)
			require.Contains(t, item.Error, "geometry")
		}
		require.ElementsMatch(t, []string{"A", "Broken", "Z"}, names)
	})
	t.Run("no matching table", func(t *testing.T) {
		r, w, m := newXuguPartitionPreflightFixture()
		m.cfg.Mode, m.cfg.Filter = "include", "Missing"
		report := m.Run(t.Context())
		require.Empty(t, r.prepared)
		require.Zero(t, r.valueScans)
		requireNoXuguTargetWrites(t, w)
		require.True(t, report.HasFailures())
		require.NotEmpty(t, report.Tables.Items)
	})
	t.Run("canceled during table preparation", func(t *testing.T) {
		r, w, m := newXuguPartitionPreflightFixture()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r.onPrepare = cancel
		report := m.Run(ctx)
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.Equal(t, []string{"A"}, r.prepared)
		require.Zero(t, r.valueScans)
		requireNoXuguTargetWrites(t, w)
		require.Zero(t, report.Tables.Success)
	})
}

type xuguPartitionPreflightWriter struct {
	*xuguRecordingWriter
	target.PartitionInspector
	profiles      int
	baselineReads int
	actual        func() *source.PartitionSpec
}

func (w *xuguPartitionPreflightWriter) InspectPartitionProfile(context.Context) (partition.Profile, error) {
	w.profiles++
	return partition.Profile{Product: "xugu", Schema: "Dst", Version: "XuguDB 12.0.0", Features: map[string]bool{"inline_xugu": true}}, nil
}

func (w *xuguPartitionPreflightWriter) InspectPartitionTable(context.Context, string) (*source.PartitionSpec, error) {
	return source.ClonePartitionSpec(w.actual()), nil
}

func (w *xuguPartitionPreflightWriter) VerifyPartitionKeyColumns(context.Context, string, *partition.Plan) error {
	return nil
}

func (w *xuguPartitionPreflightWriter) CountPartitionRows(context.Context, string, *source.PartitionSpec) (map[string]int64, error) {
	w.baselineReads++
	return nil, fmt.Errorf("仅迁移对象不需要分区行数基线")
}

func TestMySQLXuguPartitionPreflightSkipsUnneededQueries(t *testing.T) {
	t.Run("no eligible partition", func(t *testing.T) {
		r, writer, m := newXuguPartitionPreflightFixture()
		r.specs = map[string]*source.PartitionSpec{"Broken": {Unsupported: "unsupported partition"}}
		w := &xuguPartitionPreflightWriter{xuguRecordingWriter: writer}
		m.writer = w

		p := m.PreflightPartitions(t.Context())
		require.True(t, p.CanStart)
		require.Len(t, p.Issues, 1)
		require.Zero(t, w.profiles)
		require.Zero(t, r.pkReads)
		require.Zero(t, r.indexReads)
		require.Zero(t, r.fkReads)
		requireZeroXuguPreflightData(t, r, writer)
	})

	t.Run("eligible source but unsupported target plan", func(t *testing.T) {
		r, writer, m := newXuguPartitionPreflightFixture()
		spec := partitionFlowSpec()
		spec.Method = "HASH"
		r.specs = map[string]*source.PartitionSpec{"Broken": spec}
		w := &xuguPartitionPreflightWriter{xuguRecordingWriter: writer}
		m.writer = w

		p := m.PreflightPartitions(t.Context())
		require.True(t, p.CanStart)
		require.Len(t, p.Issues, 1)
		require.Equal(t, 1, w.profiles)
		require.Zero(t, r.pkReads)
		require.Zero(t, r.indexReads)
		require.Zero(t, r.fkReads)
		requireZeroXuguPreflightData(t, r, writer)
	})

	t.Run("objects only still verify the target partition plan", func(t *testing.T) {
		r, writer, m := newXuguPartitionPreflightFixture()
		r.specs = map[string]*source.PartitionSpec{"A": partitionFlowSpec()}
		m.cfg.Objects, m.cfg.TableNames = []string{"indexes"}, []string{"A"}
		w := &xuguPartitionPreflightWriter{xuguRecordingWriter: writer, actual: func() *source.PartitionSpec {
			return m.partitionState.tables["A"].Plan.Target
		}}
		m.writer = w

		p := m.PreflightPartitions(t.Context())
		require.True(t, p.Ready, "%+v", p.Issues)
		require.NotNil(t, p.Tables[0].Plan)
		require.Equal(t, 1, w.profiles)
		require.Zero(t, w.baselineReads)
		require.Equal(t, 1, r.pkReads)
		require.Equal(t, 1, r.indexReads)
		require.Zero(t, r.fkReads)
		requireZeroXuguPreflightData(t, r, writer)
	})
}

func requireZeroXuguPreflightData(t *testing.T, r *xuguPartitionPreflightReader, w *xuguRecordingWriter) {
	t.Helper()
	require.Zero(t, r.pageReads)
	require.Zero(t, r.valueScans)
	requireNoXuguTargetWrites(t, w)
}

func TestMySQLXuguCopyFailureRecordsStatement(t *testing.T) {
	_, partial, m := partialMigrationFixture("mysql", "xugu", "data", false)
	partial.failure = fmt.Errorf("表 broken 列 id 第 1 行: 值超出 BIGINT 范围")
	w := &xuguRecordingWriter{partialMigrationWriter: partial, counts: map[string]int64{}}
	m.writer, m.cfg.TargetSchema = w, "Dst"
	report := m.Run(t.Context())
	require.Equal(t, 1, report.Data.Failed)
	require.Equal(t, 2, report.Data.Success)
	require.Len(t, report.Data.Items, 1)
	failure := report.Data.Items[0]
	require.Equal(t, "data", failure.Stage)
	require.Contains(t, failure.Error, "表 Broken 第 1 页写入失败")
	require.Contains(t, failure.Error, "列 id")
	require.Contains(t, failure.Error, "超出 BIGINT 范围")
	require.Equal(t, `INSERT INTO "Dst"."broken" ("id") VALUES (?)`, failure.DDL)
	require.ElementsMatch(t, []string{"a", "z"}, w.copied)
	require.Equal(t, 1, report.Constraints.Failed)
}

func (r xuguCountFixture) CountRows(_ context.Context, table string) (int64, error) {
	return int64(len(r.rows[table])), nil
}

func TestMySQLXuguAppendReportsOnlyNewRows(t *testing.T) {
	r, w, m := partialMigrationFixture("mysql", "xugu", "", false)
	r.tables = []string{"A"}
	m.reader = xuguCountFixture{r}
	m.cfg.Content = "data_only"
	recorded := &xuguRecordingWriter{partialMigrationWriter: w, counts: map[string]int64{"a": 9}}
	m.writer = recorded
	report := m.Run(t.Context())
	require.False(t, report.HasFailures(), "%+v", report)
	require.Empty(t, recorded.attempts)
	require.EqualValues(t, 10, recorded.counts["a"])
	require.Len(t, report.RowCounts, 1)
	require.Equal(t, TableRowCount{Table: "a", Src: 1, Dst: 1, Match: true}, report.RowCounts[0])
}
