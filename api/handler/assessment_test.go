package handler

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

func TestAssessmentSupportsEveryRegisteredMigrationDirection(t *testing.T) {
	migrationHandlerTestDB(t)
	seen := make(map[[2]string]bool)
	relational := make(map[string]int)
	supported, previewOnly := 0, 0
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	GetSupportedPairs(ctx)
	var pairs []SupportedPair
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pairs))
	require.Len(t, pairs, len(supportedPairs))
	for _, pair := range pairs {
		key := [2]string{pair.Source, pair.Target}
		require.False(t, seen[key], "duplicate registry entry %v", key)
		seen[key] = true
		t.Run(pair.Source+"-"+pair.Target, func(t *testing.T) {
			src := &store.Connection{DBType: pair.Source, Host: "127.0.0.1", Port: 3306, Database: "src"}
			dst := &store.Connection{DBType: pair.Target, Host: "127.0.0.1", Port: 27017, Database: "dst", Username: "tester", Password: "fixture"}
			src.Name, src.OwnerID = t.Name()+"-src", 12
			dst.Name, dst.OwnerID = t.Name()+"-dst", 12
			require.NoError(t, store.CreateConnection(src))
			require.NoError(t, store.CreateConnection(dst))
			cfg := assessmentConfig{SrcConnID: src.ID, DstConnID: dst.ID, SrcDatabase: "src", TargetSchema: "dst", MigrateMode: "all", MigrateContent: "both"}
			if pair.Target == "mongodb" {
				cfg.TargetSchema = ""
			}
			_, err := cfg.migrationPreview(src, dst)
			require.NoError(t, err)
			data, err := json.Marshal(cfg)
			require.NoError(t, err)
			var next assessmentConfig
			require.NoError(t, json.Unmarshal(data, &next))
			_, err = next.migrationPreview(src, dst)
			require.NoError(t, err)
			require.Equal(t, cfg, next)
			work, err := prepareAssessment(data, 12, false, nil)
			require.Equal(t, err == nil, pair.SupportsAssessment)
			if dst.DBType == "gbase8a" {
				require.ErrorContains(t, err, "请在表迁移中使用预检")
				previewOnly++
				return
			}
			require.NoError(t, err)
			require.NotNil(t, work.Run)
			require.Equal(t, cfg, work.Config)
			checkAssessmentSelection(t, src, dst)
			supported++
			if dst.DBType != "mongodb" {
				relational[dst.DBType]++
				for _, mode := range []string{"all", "include", "exclude"} {
					for _, content := range []string{"both", "schema_only", "data_only"} {
						if isDamengNativePair(src.DBType, dst.DBType) && (mode != "all" || content != "both") {
							continue
						}
						variant := cfg
						// Resolve defaults again for each content mode.
						variant.MigrateTriggers, variant.MigrateRoutines = nil, nil
						variant.MigrateMode, variant.MigrateContent = mode, content
						if mode != "all" {
							variant.TableFilter = "orders*"
						}
						req, err := variant.migrationPreview(src, dst)
						require.NoError(t, err, "%s/%s", mode, content)
						require.Equal(t, variant.TargetSchema, req.TargetSchema)
						require.Equal(t, mode, req.MigrateMode)
						require.Equal(t, content, req.MigrateContent)
					}
				}
			}
		})
	}
	require.Equal(t, 145, supported)
	require.Equal(t, 3, previewOnly)
	require.Equal(t, map[string]int{
		"postgres": 11, "gaussdb": 11, "highgo": 11, "vastbase": 11, "gbase": 11, "seabox": 11, "kingbase": 11,
		"mysql": 12, "dameng": 12, "oracle": 10, "sqlserver": 10, "xugu": 8, "oscar": 4,
	}, relational)
}

func TestAssessmentConfigAndRecheckAreOwnerScoped(t *testing.T) {
	migrationHandlerTestDB(t)
	for _, c := range []store.Connection{
		{ID: 1, OwnerID: 12, Name: "source", DBType: "mysql", Database: "src", Password: "secret123"},
		{ID: 2, OwnerID: 12, Name: "dest", DBType: "postgres", Database: "dst", Password: "secret456"},
		{ID: 3, OwnerID: 15, Name: "foreign", DBType: "postgres", Database: "dst"},
	} {
		require.NoError(t, store.CreateConnection(&c))
	}
	cfg := assessmentConfig{SrcConnID: 1, DstConnID: 2, SrcDatabase: "src", TargetSchema: "public", MigrateMode: "include", TableFilter: "sales_*", MigrateContent: "both", ViewNames: []string{"v_sales"}}
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	work, err := prepareAssessment(raw, 12, false, nil)
	require.NoError(t, err)
	require.NotNil(t, work.Run)
	saved, err := json.Marshal(work.Config)
	require.NoError(t, err)
	require.NotContains(t, string(saved), "secret")
	parent := &store.AnalysisJob{ConfigJSON: string(saved)}
	_, err = prepareAssessment(nil, 15, false, parent)
	require.ErrorContains(t, err, "源库")
	recheck, err := prepareAssessment(nil, 12, false, parent)
	require.NoError(t, err)
	require.Equal(t, work.Config, recheck.Config)
	cfg.DstConnID = 3
	raw, err = json.Marshal(cfg)
	require.NoError(t, err)
	_, err = prepareAssessment(raw, 12, false, nil)
	require.ErrorContains(t, err, "目标库")
	_, err = prepareAssessment(raw, 12, true, nil)
	require.NoError(t, err)
	require.NoError(t, store.DB.Model(&store.Connection{}).Where("id = ?", 1).Update("database", "renamed").Error)
	_, err = prepareAssessment(nil, 12, false, parent)
	require.ErrorContains(t, err, "数据库已变化")
}

func TestAssessmentRejectsUnsafeOrAmbiguousScope(t *testing.T) {
	src, dst := &store.Connection{DBType: "mysql", Database: "src"}, &store.Connection{DBType: "postgres", Database: "dst"}
	for _, tc := range []struct{ mode, filter string }{
		{"all", "foo"}, {"include", ""}, {"include", "ab, "}, {"exclude", "["}, {"invalid", "*"},
	} {
		cfg := assessmentConfig{SrcDatabase: "src", TargetSchema: "public", MigrateMode: tc.mode, TableFilter: tc.filter}
		_, err := cfg.migrationPreview(src, dst)
		require.Error(t, err)
	}
	_, err := prepareAssessment(json.RawMessage(`{"src_conn_id":1,"dst_conn_id":2,"password":"secret"}`), 12, false, nil)
	require.ErrorContains(t, err, "配置无效")
}

func TestAssessmentExcelIncludesAllAndRiskOnly(t *testing.T) {
	report := datamigrate.AssessmentReport{
		Items: []datamigrate.AssessmentFinding{
			{Kind: "column", Name: "id", Status: "passed", Reason: "已映射"},
			{Kind: "table", Name: "=1+1", Status: "blocked", Reason: "目标表不存在", Suggestion: "核对名称"},
			{Kind: "permission", Name: "写入权限", Status: "unchecked", Reason: "未试写"},
			{Kind: "existing", Name: "同名目标表", Status: "warning", Reason: "目标库存在 1 张同名表"},
			{Kind: "table", Name: "Orders", Table: "Orders", Target: "ORDERS", Status: "passed", Reason: "已核对表结构，存在同名目标表"},
		},
		Notes: []string{"未执行目标 DDL"},
	}
	data, err := json.Marshal(report)
	require.NoError(t, err)
	f, err := assessmentExcel(&store.AnalysisJob{ConfigJSON: `{"migrate_mode":"all","migrate_content":"both"}`, ReportJSON: string(data), JobID: "check-1"})
	require.NoError(t, err)
	defer f.Close()
	buf, err := f.WriteToBuffer()
	require.NoError(t, err)
	xlsx, err := excelize.OpenReader(buf)
	require.NoError(t, err)
	defer xlsx.Close()
	all, err := xlsx.GetRows("全部检查")
	require.NoError(t, err)
	require.Len(t, all, 6)
	require.Equal(t, "ORDERS", all[5][5])
	require.Equal(t, "已核对表结构，存在同名目标表", all[5][7])
	risks, err := xlsx.GetRows("风险清单")
	require.NoError(t, err)
	require.Len(t, risks, 4)
	require.Equal(t, "=1+1", risks[1][2])
	require.Equal(t, "未检查", risks[2][6])
	require.Equal(t, "目标库存在 1 张同名表", risks[3][7])
	formula, err := xlsx.GetCellFormula("风险清单", "C2")
	require.NoError(t, err)
	require.Empty(t, formula)
}

func TestAssessmentReportSummaryAndRedaction(t *testing.T) {
	const diagnostic = "source-secret and target%2Bsecret"
	r := datamigrate.AssessmentReport{
		Counts:       datamigrate.AssessmentCounts{Total: 4, Passed: 1, Blocked: 3},
		TableSummary: &datamigrate.AssessmentTableSummary{Total: 2, Affected: 1, Blocked: 1},
		TaskImpact:   "partial",
		Items: []datamigrate.AssessmentFinding{{Status: "blocked", Reason: diagnostic, Suggestion: diagnostic,
			Details: []datamigrate.AssessmentDetail{{Reason: diagnostic, Suggestion: diagnostic}}}},
		Evidence: []datamigrate.AssessmentEvidence{{Reason: diagnostic}},
		Coverage: []datamigrate.AssessmentCoverage{{Reason: diagnostic}},
	}
	redactAssessmentReport(&r, analysisWork{Source: &store.Connection{Password: "source-secret"}, Target: &store.Connection{Password: "target+secret"}})
	raw, err := json.Marshal(r)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "secret")
	summary := assessmentHistorySummary(r)
	require.Contains(t, summary, "部分表受阻")
	require.Contains(t, summary, "受阻 1 张")
	require.Contains(t, summary, "阻止 3")
}
