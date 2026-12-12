package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/validation"
	"dbgold/store"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

type compareMemory struct {
	meta validation.Table
	rows []map[string]any
}

func (s *compareMemory) DescribeValidationTable(ctx context.Context, _ string) (validation.Table, error) {
	return s.meta, ctx.Err()
}
func (s *compareMemory) OpenValidationScan(ctx context.Context, _ string, cols []validation.Column) (validation.RowStream, error) {
	return &compareStream{cols: cols, rows: s.rows}, ctx.Err()
}

type compareStream struct {
	cols []validation.Column
	rows []map[string]any
}

func (s *compareStream) Next(ctx context.Context) ([]any, error) {
	if len(s.rows) == 0 {
		return nil, io.EOF
	}
	var values []any
	for _, c := range s.cols {
		values = append(values, s.rows[0][c.Name])
	}
	s.rows = s.rows[1:]
	return values, ctx.Err()
}
func (s *compareStream) Close() error { return nil }

func TestDataCompareProjectionPreservesMetadataAndMigrationRules(t *testing.T) {
	sourceMeta := validation.Table{Columns: []validation.Column{{Name: "id", Kind: validation.Number}, {Name: "body", Kind: validation.Text}, {Name: "skip", Kind: validation.Unsupported}}, PrimaryKey: []string{"id"}}
	targetMeta := validation.Table{Columns: []validation.Column{{Name: "created", Kind: validation.Timestamp}, {Name: "body", Kind: validation.Text}, {Name: "ID", Kind: validation.Number}}, PrimaryKey: []string{"ID"}}
	src := &compareMemory{meta: sourceMeta, rows: []map[string]any{{"id": "1", "body": "x"}, {"id": "2", "body": "y"}}}
	dst := &compareMemory{meta: targetMeta, rows: []map[string]any{{"ID": "2", "body": "z"}, {"ID": "1", "body": "x"}}}
	m := compareMapping{Source: "Orders", Target: "orders", Columns: map[string]string{"id": "ID"}, IgnoreSource: []string{"skip"}, IgnoreTarget: []string{"created"}}
	a, b, p, err := planCompareContent(t.Context(), src, dst, m)
	require.NoError(t, err)
	r := validation.Validate(t.Context(), a, b, p)
	require.Equal(t, validation.StatusMismatch, r.Status, r.Error)
	require.EqualValues(t, 1, r.ChangedRows)
	require.Equal(t, "body", r.Samples[0].Fields[0].Column)
	require.Equal(t, "y", r.Samples[0].Fields[0].Source.Text)
	require.Equal(t, "z", r.Samples[0].Fields[0].Target.Text)
	require.NotEqual(t, validation.StatusPassed, validation.Validate(t.Context(), src, dst, p).Status)
	dst.meta.Columns[0].Precision = 123
	require.ErrorContains(t, func() error { _, err := b.DescribeValidationTable(t.Context(), m.Target); return err }(), "定义或主键发生变化")
	for _, f := range []func(*compareMapping){
		func(m *compareMapping) { m.IgnoreSource = []string{"id"} },
		func(m *compareMapping) { m.IgnoreTarget = []string{"ID"} },
		func(m *compareMapping) { m.IgnoreTarget = nil },
		func(m *compareMapping) { m.Columns = map[string]string{"id": "body"} },
		func(m *compareMapping) { m.Columns = map[string]string{"id": "ID", "absent": "other"} },
		func(m *compareMapping) { m.IgnoreTarget = []string{"deleted"} },
	} {
		changed := m
		f(&changed)
		_, _, _, err = planCompareContent(t.Context(), src, dst, changed)
		require.Error(t, err)
	}
}

func TestDataCompareLeafTotalsAndIdentity(t *testing.T) {
	spec := &source.PartitionSpec{Partitions: []source.Partition{{Name: "parent", Subpartition: &source.PartitionSpec{Partitions: []source.Partition{{Name: "x"}, {Name: "y"}}}}}}
	left, err := compareLeafCounts(spec, "mysql", "App", map[string]int64{"App.x": 11, "App.y": 9})
	require.NoError(t, err)
	right, err := compareLeafCounts(spec, "postgres", "Dst", map[string]int64{"Dst.x": 10, "Dst.y": 10})
	require.NoError(t, err)
	require.EqualValues(t, 20, left.total)
	require.Equal(t, left.total, right.total)
	leaves, ok := matchCompareLeaves(left, right, nil)
	require.True(t, ok)
	require.Len(t, leaves, 2)
	require.NotEqual(t, leaves[0].SourceRows, leaves[0].TargetRows)
	_, ok = matchCompareLeaves(left, right, []partition.Mapping{{SourceName: "x", TargetName: "x"}, {SourceName: "y", TargetName: "x"}})
	require.False(t, ok)
	_, err = compareLeafCounts(spec, "mysql", "App", map[string]int64{"App.x": 0})
	require.Error(t, err)
}

func TestDataCompareScopedReadOnlyCountsAndFailureIsolation(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	left, right := &compareReader{db: db, product: "oracle", namespace: "SRC"}, &compareReader{db: db, product: "oracle", namespace: "DST"}
	cfg := compareConfig{Mode: "count", Scope: "include", Tables: []string{"MISSING", "BAD", "EXCLUDED", "OK", "DIFF"}, ExcludedTables: []string{"EXCLUDED"}, Mappings: []compareMapping{{Source: "OK", Target: "ARCHIVE"}}}
	expect := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"TABLE_NAME"}) }
	mock.ExpectQuery("SELECT t.TABLE_NAME.*IN").WithArgs("SRC", "MISSING", "BAD", "OK", "DIFF").WillReturnRows(expect().AddRow("MISSING").AddRow("BAD").AddRow("OK").AddRow("DIFF"))
	mock.ExpectQuery("SELECT t.TABLE_NAME.*IN").WithArgs("DST", "MISSING", "BAD", "ARCHIVE", "DIFF").WillReturnRows(expect().AddRow("BAD").AddRow("ARCHIVE").AddRow("DIFF"))
	part := func(ns, name string) *sqlmock.ExpectedQuery {
		return mock.ExpectQuery("SELECT PARTITIONING_TYPE.*ALL_PART_TABLES").WithArgs(ns, name)
	}
	part("SRC", "BAD").WillReturnError(errors.New("denied private-password"))
	pair := func(src, dst string, n1, n2 int64) {
		part("SRC", src).WillReturnRows(expect())
		part("DST", dst).WillReturnRows(expect())
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM \"SRC\".\"" + src + "\"")).WillReturnRows(expect().AddRow(n1))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM \"DST\".\"" + dst + "\"")).WillReturnRows(expect().AddRow(n2))
	}
	pair("OK", "ARCHIVE", 25, 25)
	pair("DIFF", "DIFF", 2, 3)
	res, err := compareWithReaders(t.Context(), cfg, left, right, time.Now(), func(string, int, int) {}, analysisWork{Source: &store.Connection{Password: "private-password"}})
	require.NoError(t, err)
	require.Equal(t, "incomplete", res.Outcome)
	r := res.Report.(compareReport)
	require.Equal(t, 4, r.Total)
	require.Equal(t, 1, r.Passed)
	require.Equal(t, 1, r.Mismatch)
	require.Equal(t, 2, r.Incomplete)
	require.Contains(t, r.Tables[0].Error, "不存在")
	require.NotContains(t, r.Tables[1].Error, "private-password")
	require.NoError(t, mock.ExpectationsWereMet())
	require.NoError(t, compareRecheck(&cfg, r))
	require.Equal(t, []string{"MISSING", "BAD", "DIFF"}, cfg.Tables)
	require.Empty(t, cfg.Mappings)
}

func TestDataCompareScopeAndRejectInvalidMappings(t *testing.T) {
	names := []string{"A", "B", "C", "Bills"}
	cfg := compareConfig{Mode: "content", Scope: "exclude", Tables: []string{"B"}}
	require.Equal(t, []string{"A", "C", "Bills"}, compareScope(cfg, names))
	cfg.Scope = "include"
	cfg.Tables = []string{"B*"}
	cfg.UsePatterns = true
	require.Equal(t, []string{"B", "Bills"}, compareScope(cfg, names))
	cfg.UsePatterns = false
	require.Equal(t, cfg.Tables, compareScope(cfg, names))
	cfg.Tables = nil
	require.Error(t, cfg.validate())
	cfg.Scope = "all"
	cfg.Mappings = []compareMapping{{Source: "A", Target: "a"}, {Source: "B", Target: "a"}}
	require.Error(t, cfg.validate())
	cfg.Mappings = cfg.Mappings[:1]
	cfg.Mappings[0].Columns = map[string]string{"i": "k", "j": "k"}
	require.Error(t, cfg.validate())
	cfg.Mappings[0].Columns = map[string]string{"j": "k"}
	cfg.Mappings[0].IgnoreTarget = []string{"k"}
	require.Error(t, cfg.validate())
	require.Error(t, compareRecheck(&cfg, compareReport{}))
	_, err := prepareDataCompare([]byte(`{"sql":"untrusted text"}`), 1, false, nil)
	require.ErrorContains(t, err, "请求格式")
}

func TestDataCompareOwnedHistoryPreloadAndRecheck(t *testing.T) {
	conn := seedDatabaseConnection(t)
	j := store.DataMigrationJob{JobID: "data-old", OwnerID: 1, SrcConnID: conn.ID, DstConnID: conn.ID, SrcDBType: "postgres", DstDBType: "postgres", SourceDatabase: conn.Database, SourceSchema: "old", DstSchema: "new", MigrateMode: "include", TableFilter: "ABC,DEF", MigrateContent: "data_only"}
	require.NoError(t, store.CreateDataMigrationJob(&j))
	obj := repair.Object{Kind: "table", SourceTable: "ABC", Table: "abc", ColumnMapping: map[string]string{"ID": "id"}}
	require.NoError(t, store.DB.Create(&store.MigrationRepairObject{ObjectID: "ABC", JobID: j.JobID, ObjectJSON: repairJSON(obj)}).Error)
	request := func(user uint) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("userID", user)
		c.Set("role", "user")
		c.Params = gin.Params{{Key: "jobID", Value: j.JobID}}
		DataCompareFromMigration(c)
		return w
	}
	require.Equal(t, http.StatusNotFound, request(2).Code)
	w := request(1)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NotContains(t, w.Body.String(), conn.Password)
	var cfg compareConfig
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &cfg))
	require.Equal(t, []string{"ABC", "DEF"}, cfg.Tables)
	require.Equal(t, "old", cfg.Source.Namespace)
	require.Equal(t, "new", cfg.Target.Namespace)
	require.Equal(t, "id", cfg.Mappings[0].Columns["ID"])
	var count int64
	require.NoError(t, store.DB.Model(&store.MigrationRepairBinding{}).Count(&count).Error)
	require.Zero(t, count, "independent comparison must never backfill legacy repair state")
	_, err := prepareDataCompare(w.Body.Bytes(), 2, false, nil)
	require.Error(t, err)
	parent := &store.AnalysisJob{ConfigJSON: w.Body.String(), ReportJSON: `{"tables":[{"source_table":"ABC","status":"mismatch"},{"source_table":"DEF","status":"passed"}]}`}
	work, err := prepareDataCompare(nil, 1, false, parent)
	require.NoError(t, err)
	require.Equal(t, []string{"ABC"}, work.Config.(compareConfig).Tables)
	require.NoError(t, store.UpdateConnection(conn.ID, map[string]any{"host": "other"}))
	_, err = prepareDataCompare(nil, 1, false, parent)
	require.ErrorContains(t, err, "连接已变更")
}

func TestDataCompareHistoryExclusionsPreservedAcrossScopes(t *testing.T) {
	conn := seedDatabaseConnection(t)
	j := store.DataMigrationJob{JobID: "with-exclusions", OwnerID: 1, SrcConnID: conn.ID, DstConnID: conn.ID,
		SrcDBType: "postgres", DstDBType: "postgres", SourceDatabase: conn.Database, SourceSchema: "old", DstSchema: "new",
		MigrateMode: "all", Status: "done", ExcludedObjects: `[{"kind":"table","name":"AB"},{"kind":"table","name":"A*"},{"kind":"table","name":"AB"},{"kind":"index","table":"AC","name":"pk"}]`}
	require.NoError(t, store.CreateDataMigrationJob(&j))
	obj := repair.Object{Kind: "table", SourceTable: "AB", Table: "ab"}
	require.NoError(t, store.DB.Create(&store.MigrationRepairObject{ObjectID: "AB", JobID: j.JobID, ObjectJSON: repairJSON(obj)}).Error)
	cfg, err := compareMigrationConfig(&j, 1, false)
	require.NoError(t, err)
	require.Equal(t, []string{"A*", "AB"}, cfg.ExcludedTables)
	require.Empty(t, cfg.Mappings)
	names := []string{"AB", "AC", "A*", "B"}
	require.Equal(t, []string{"AC", "B"}, compareScope(cfg, names))
	cfg.Scope, cfg.Tables, cfg.UsePatterns = "include", []string{"A*"}, true
	require.Equal(t, []string{"AC"}, compareScope(cfg, names))
	cfg.Scope = "exclude"
	require.Equal(t, []string{"B"}, compareScope(cfg, names))
	cfg.UsePatterns, cfg.Tables = false, []string{"B"}
	require.Equal(t, []string{"AC"}, compareScope(cfg, names))
	cfg.ExcludedTables = nil // Clients predating this field must not widen a historical task.
	data, err := json.Marshal(cfg)
	require.NoError(t, err)
	work, err := prepareDataCompare(data, 1, false, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"AC"}, compareScope(work.Config.(compareConfig), names))
	j.Status = "running"
	require.NoError(t, store.UpdateDataMigrationJob(&j))
	_, err = prepareDataCompare(data, 1, false, nil)
	require.ErrorContains(t, err, "已结束")
	_, err = compareMigrationConfig(&j, 1, false)
	require.ErrorContains(t, err, "已结束")
	j.Status, j.MigrateObjects = "done", "view"
	_, err = compareMigrationConfig(&j, 1, false)
	require.ErrorContains(t, err, "表迁移")
	j.MigrateObjects, j.ExcludedObjects = "", "["
	_, err = compareMigrationConfig(&j, 1, false)
	require.ErrorContains(t, err, "排除")
}

func TestDataCompareCountOnlyTargetsAndCatalogCopy(t *testing.T) {
	src := seedDatabaseConnection(t)
	dst := &store.Connection{OwnerID: 1, Name: "doc", DBType: "mongodb", Database: "dst"}
	require.NoError(t, store.CreateConnection(dst))
	cfg := compareConfig{Mode: "content", Scope: "all", Source: compareEndpoint{ConnectionID: src.ID, Catalog: "copy", Namespace: "sales"}, Target: compareEndpoint{ConnectionID: dst.ID, Catalog: "dst", Namespace: "dst"}}
	_, err := prepareDataCompare([]byte(repairJSON(cfg)), 1, false, nil)
	require.ErrorContains(t, err, "文档数")
	cfg.Mode = "count"
	work, err := prepareDataCompare([]byte(repairJSON(cfg)), 1, false, nil)
	require.NoError(t, err)
	require.Equal(t, "copy", work.Source.Database)
	saved, err := store.GetConnection(src.ID)
	require.NoError(t, err)
	require.Equal(t, "Original", saved.Database)
	cfg.Source, cfg.Target = cfg.Target, cfg.Source
	_, err = prepareDataCompare([]byte(repairJSON(cfg)), 1, false, nil)
	require.ErrorContains(t, err, "数据库方向")
}

func TestDataCompareExcelSampleCapAndLiteralText(t *testing.T) {
	field := validation.FieldDifference{Column: "amount", Source: &validation.ValueSummary{Text: "=1+1"}, Target: &validation.ValueSummary{Text: "value", Truncated: true, Length: 345}}
	row := compareTable{TableResult: validation.TableResult{SourceTable: "A", TargetTable: "B", Status: "mismatch", ChangedRows: 300}, IgnoreSource: []string{"ignored"}, Columns: map[string]string{"amount": "TOTAL"}}
	for range 22 {
		row.Samples = append(row.Samples, validation.Difference{Type: "changed", Fields: []validation.FieldDifference{field}})
	}
	report := compareReport{Total: 1, Mismatch: 1, Tables: []compareTable{row}}
	f, err := dataCompareExcel(&store.AnalysisJob{JobID: "one", ConfigJSON: `{"mode":"content"}`, ReportJSON: repairJSON(report)})
	require.NoError(t, err)
	defer f.Close()
	buf, err := f.WriteToBuffer()
	require.NoError(t, err)
	check, err := excelize.OpenReader(buf)
	require.NoError(t, err)
	defer check.Close()
	require.True(t, slices.Contains(check.GetSheetList(), "字段映射"))
	rows, err := check.GetRows("差异样例")
	require.NoError(t, err)
	require.Len(t, rows, 21)
	require.Equal(t, "=1+1", rows[1][7])
	require.Contains(t, rows[1][8], "已截断")
	formula, err := check.GetCellFormula("差异样例", "H2")
	require.NoError(t, err)
	require.Empty(t, formula)
	changed, err := check.GetCellValue("表统计", "H2")
	require.NoError(t, err)
	require.Equal(t, "300", changed)
	limit, err := check.GetCellValue("表统计", "N2")
	require.NoError(t, err)
	require.Contains(t, limit, "样例上限")
	value := compareValueText(&validation.ValueSummary{Text: strings.Repeat("你", 257)})
	require.Equal(t, 256, strings.Count(value, "你"))
	require.Contains(t, value, "已截断，原值 771 字节")
}

func TestDataCompareRejectsLostHistoricalPartitions(t *testing.T) {
	for _, mode := range []string{"count", "content"} {
		t.Run(mode, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			left := &compareMemory{meta: validation.Table{Columns: []validation.Column{{Name: "id", Kind: validation.Number}}}}
			right := &compareMemory{meta: left.meta}
			src := &compareReader{db: db, product: "oracle", namespace: "SRC", scan: left}
			dst := &compareReader{db: db, product: "oracle", namespace: "DST", scan: right}
			m := compareMapping{Source: "A", Target: "B", Partitions: []partition.Mapping{{SourceName: "Jan", TargetName: "JAN"}}}
			for _, args := range [][2]string{{"SRC", "A"}, {"DST", "B"}} {
				mock.ExpectQuery("SELECT PARTITIONING_TYPE.*ALL_PART_TABLES").WithArgs(args[0], args[1]).WillReturnRows(sqlmock.NewRows([]string{"PARTITIONING_TYPE", "SUBPARTITIONING_TYPE", "INTERVAL"}))
			}
			row := compareTable{}
			err = compareOne(t.Context(), src, dst, m, mode, &row)
			require.ErrorContains(t, err, "原分区映射")
			require.NotEqual(t, validation.StatusPassed, row.Status)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestDataCompareHistoricalMappingSurvivesPartialLedger(t *testing.T) {
	conn := seedDatabaseConnection(t)
	j := store.DataMigrationJob{JobID: "partition-history", OwnerID: 1, SrcConnID: conn.ID, DstConnID: conn.ID, SrcDBType: "postgres", DstDBType: "postgres", SourceDatabase: conn.Database, SourceSchema: "before", DstSchema: "after", MigrateMode: "all"}
	require.NoError(t, store.CreateDataMigrationJob(&j))
	require.NoError(t, store.CreateDataMigrationReport(&store.DataMigrationReport{JobID: j.JobID, ReportJSON: `{"partition_migration":{"tables":[{"source_table":"Sales","target_table":"sales","plan":{"mapping":[{"source_name":"Jan","target_name":"jan"}]}}]},"dataValidation":{"tables":[{"source_table":"Sales PARTITION Jan","target_table":"sales PARTITION jan"}]}}`}))
	for i, sourceTable := range []string{"", "Sales"} {
		obj := repair.Object{Kind: "table", SourceName: "Sales", SourceTable: sourceTable, Table: "sales", ColumnMapping: map[string]string{"ID": "id"}, PartitionPlan: &partition.Plan{}}
		require.NoError(t, store.DB.Create(&store.MigrationRepairObject{ObjectID: []string{"legacy", "partial"}[i], JobID: j.JobID, ObjectJSON: repairJSON(obj)}).Error)
		cfg, err := compareMigrationConfig(&j, 1, false)
		require.NoError(t, err)
		require.Len(t, cfg.Mappings, 1)
		require.Equal(t, "id", cfg.Mappings[0].Columns["ID"])
		require.Equal(t, []partition.Mapping{{SourceName: "Jan", TargetName: "jan"}}, cfg.Mappings[0].Partitions)
	}
}

func TestDataCompareMappedCompoundKeyAndKeylessMultiplicity(t *testing.T) {
	src := &compareMemory{meta: validation.Table{PrimaryKey: []string{"tenant", "seq"}, Columns: []validation.Column{
		{Name: "tenant", Kind: validation.Number}, {Name: "seq", Kind: validation.Number},
		{Name: "amount", Kind: validation.Number}, {Name: "note", Kind: validation.Text}, {Name: "payload", Kind: validation.Binary},
	}}}
	dst := &compareMemory{meta: validation.Table{Columns: []validation.Column{
		{Name: "payload", Kind: validation.Binary}, {Name: "seq", Kind: validation.Number},
		{Name: "acct", Kind: validation.Number}, {Name: "amount", Kind: validation.Number}, {Name: "note", Kind: validation.Text},
	}}}
	m := compareMapping{Source: "left", Target: "right", Columns: map[string]string{"tenant": "acct"}}
	compare := func() validation.TableResult {
		t.Helper()
		a, b, plan, err := planCompareContent(t.Context(), src, dst, m)
		require.NoError(t, err)
		return validation.Validate(t.Context(), a, b, plan)
	}
	const precise = "12345678901234567890123456.00000001"
	for i := 1; i <= 2; i++ {
		src.rows = append(src.rows, map[string]any{"tenant": i, "seq": 1, "amount": precise, "note": nil, "payload": []byte{0, 255, 6}})
		dst.rows = append(dst.rows, map[string]any{"acct": i, "seq": 1, "amount": precise + "0", "note": nil, "payload": []byte{0, 255, 6}})
	}
	slices.Reverse(dst.rows)
	r := compare()
	require.Equal(t, validation.StatusPassed, r.Status, r.Error)
	dst.rows[0]["amount"] = "12345678901234567890123456.00000002"
	dst.rows[0]["note"] = ""
	dst.rows[0]["payload"] = []byte{0, 255, 5}
	r = compare()
	require.EqualValues(t, 1, r.ChangedRows)
	require.Len(t, r.Samples, 1)
	require.Len(t, r.Samples[0].Fields, 3)
	dst.rows = append(dst.rows, dst.rows[1])
	r = compare()
	require.EqualValues(t, 1, r.DuplicateKeys)
	require.EqualValues(t, 1, r.ExtraRows)
	src.meta.PrimaryKey = nil
	src.rows = append(src.rows, src.rows[1])
	r = compare()
	require.EqualValues(t, 0, r.DuplicateKeys)
	require.EqualValues(t, 2, r.MissingRows)
	require.EqualValues(t, 2, r.ExtraRows)
}
