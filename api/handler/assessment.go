package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"dbgold/datamigrate"
	"dbgold/datamigrate/source"
	"dbgold/store"
)

// Restrict saved input to migration settings. A view inventory is supplemental
// to the selected tables; never turn it into a wide table or object migration.
type assessmentConfig struct {
	Scope             *migrationSelection `json:"scope,omitempty"`
	SrcConnID         uint                `json:"src_conn_id"`
	DstConnID         uint                `json:"dst_conn_id"`
	SrcDatabase       string              `json:"src_database"`
	TargetSchema      string              `json:"target_schema"`
	SourceCatalog     string              `json:"source_catalog"`
	TargetCatalog     string              `json:"target_catalog"`
	MigrateMode       string              `json:"migrate_mode"`
	TableFilter       string              `json:"table_filter"`
	MigrateContent    string              `json:"migrate_content"`
	LowerCaseNames    bool                `json:"lower_case_names"`
	CharInLength      bool                `json:"char_in_length"`
	UseNvarchar2      bool                `json:"use_nvarchar2"`
	ChangeOwner       *bool               `json:"change_owner,omitempty"`
	Distributed       bool                `json:"distributed"`
	MigrateTriggers   *bool               `json:"migrate_triggers,omitempty"`
	MigrateRoutines   *bool               `json:"migrate_routines,omitempty"`
	OverwriteExisting bool                `json:"overwrite_existing"`
	MongoWriteMode    string              `json:"mongo_write_mode,omitempty"`
	ViewNames         []string            `json:"view_names,omitempty"`
	ScanSpecialValues bool                `json:"scan_special_values,omitempty"`

	CharLengthMultiplier *float64 `json:"char_length_multiplier,omitempty"`
	ScaleFixedChar       bool     `json:"scale_fixed_char,omitempty"`
}

func (cfg *assessmentConfig) migrationPreview(src, dst *store.Connection) (startDataMigrationRequest, error) {
	var empty startDataMigrationRequest
	if cfg.SourceCatalog != "" && cfg.SourceCatalog != src.Database || cfg.TargetCatalog != "" && cfg.TargetCatalog != dst.Database {
		return empty, errors.New("连接中的数据库已变化，请重新选择连接和范围")
	}
	cfg.SourceCatalog, cfg.TargetCatalog = src.Database, dst.Database
	if strings.TrimSpace(cfg.SrcDatabase) == "" {
		return empty, errors.New("请选择源数据库或 Schema")
	}
	if cfg.TargetSchema == "" && dst.DBType != "mongodb" && dst.DBType != "oracle" {
		return empty, errors.New("请选择目标数据库或 Schema")
	}
	switch cfg.MigrateMode {
	case "all":
		if strings.TrimSpace(cfg.TableFilter) != "" {
			return empty, errors.New("全部表模式不能附加筛选条件")
		}
	case "include", "exclude":
		for _, p := range strings.Split(cfg.TableFilter, ",") {
			if strings.TrimSpace(p) == "" {
				return empty, errors.New("请填写有效的表名或通配符")
			}
			if _, err := filepath.Match(strings.TrimSpace(p), ""); err != nil {
				return empty, errors.New("表名通配符无效")
			}
		}
	default:
		return empty, errors.New("请选择迁移范围")
	}
	switch cfg.MigrateContent {
	case "":
		cfg.MigrateContent = "both"
	case "both", "schema_only", "data_only":
	default:
		return empty, errors.New("迁移内容无效")
	}
	if len(cfg.ViewNames) > 0 {
		if err := validateViewMigration(src.DBType, dst.DBType); err != nil {
			return empty, err
		}
		if err := validateMySQLViewNames(cfg.ViewNames); err != nil {
			return empty, err
		}
	}
	if cfg.ScanSpecialValues && (cfg.MigrateContent == "schema_only" || dst.DBType == "mongodb" ||
		(src.DBType != "mysql" && !source.IsPGFamily(src.DBType)) || isMySQLNativePair(src.DBType, dst.DBType)) {
		return empty, errors.New("此方向或迁移内容不支持额外的特殊值扫描")
	}
	if cfg.OverwriteExisting && (cfg.MigrateContent == "data_only" || !isPGFamilyPair(src.DBType, dst.DBType) && !isMySQLNativePair(src.DBType, dst.DBType) && !isDamengNativePair(src.DBType, dst.DBType)) {
		return empty, errors.New("所选迁移方向或内容不支持设置覆盖重建")
	}
	req := startDataMigrationRequest{
		SrcConnID: cfg.SrcConnID, DstConnID: cfg.DstConnID,
		SrcDatabase: cfg.SrcDatabase, TargetSchema: cfg.TargetSchema,
		MigrateMode: cfg.MigrateMode, TableFilter: cfg.TableFilter, MigrateContent: cfg.MigrateContent,
		LowerCaseNames: cfg.LowerCaseNames, ChangeOwner: cfg.ChangeOwner, CharInLength: cfg.CharInLength, UseNvarchar2: cfg.UseNvarchar2,
		CharLengthMultiplier: cfg.CharLengthMultiplier, ScaleFixedChar: cfg.ScaleFixedChar,
		Distributed: cfg.Distributed, OverwriteExisting: cfg.OverwriteExisting, MigrateTriggers: cfg.MigrateTriggers, MigrateRoutines: cfg.MigrateRoutines,
		MongoWriteMode: cfg.MongoWriteMode,
	}
	if err := validateMigrationPreview(&req, src, dst); err != nil {
		return empty, err
	}
	cfg.MongoWriteMode = req.MongoWriteMode
	if dst.DBType != "mongodb" {
		trigger := resolveTriggerMigration(src.DBType, dst.DBType, req.MigrateContent, req.MigrateTriggers)
		if err := validateTriggerMigration(src.DBType, dst.DBType, req.MigrateContent, trigger); err != nil {
			return empty, err
		}
		cfg.MigrateTriggers = &trigger
		routines := resolveRoutineMigration(src.DBType, dst.DBType, req.MigrateContent, req.MigrateRoutines)
		cfg.MigrateRoutines = &routines
		cfg.LowerCaseNames, cfg.CharInLength, cfg.UseNvarchar2 = req.LowerCaseNames, req.CharInLength, req.UseNvarchar2
		owner, distributed := resolveOwnerAndDistribution(src.DBType, dst.DBType, migrationChangeOwner(src.DBType, dst.DBType, req.ChangeOwner), req.Distributed)
		cfg.ChangeOwner, cfg.Distributed = &owner, distributed
	}
	return req, nil
}

// GBase 8a exposes its checks through table migration only.
func supportsIndependentAssessment(target string) bool { return target != "gbase8a" }

func prepareAssessment(raw json.RawMessage, owner uint, admin bool, parent *store.AnalysisJob) (analysisWork, error) {
	var cfg assessmentConfig
	var w analysisWork
	if parent != nil {
		raw = json.RawMessage(parent.ConfigJSON)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil || cfg.SrcConnID == 0 || cfg.DstConnID == 0 {
		return w, errors.New("评估配置无效，请选择已保存的源库和目标库连接")
	}
	src, err := store.GetConnectionOwned(cfg.SrcConnID, owner, admin)
	if err != nil {
		return w, errors.New("源库连接不存在或无权访问")
	}
	dst, err := store.GetConnectionOwned(cfg.DstConnID, owner, admin)
	if err != nil {
		return w, errors.New("目标库连接不存在或无权访问")
	}
	if !supportsIndependentAssessment(dst.DBType) {
		return w, errors.New("GBase 8a 暂不支持独立迁移评估，请在表迁移中使用预检")
	}
	src, dst, err = cfg.Scope.resolve(src, dst, cfg.SrcDatabase, cfg.TargetSchema)
	if err != nil {
		return w, err
	}
	req, err := cfg.migrationPreview(src, dst)
	if err != nil {
		return w, err
	}
	w = analysisWork{Config: cfg, Source: src, Target: dst}
	w.Run = func(ctx context.Context, progress func(string, int, int)) (analysisResult, error) {
		var report datamigrate.AssessmentReport
		if dst.DBType == "mongodb" {
			progress("检查源表映射和目标集合", 0, 0)
			p := executeMongoTask(ctx, nil, nil, src, dst, req.SrcDatabase, req.mongoConfig())
			report = datamigrate.AssessMongo(p.MongoPreflight)
		} else {
			_, e := withMigrationPreview(ctx, owner, src, dst, req, func(ctx context.Context, m *datamigrate.Migrator) {
				report = m.AssessCompatibility(ctx, datamigrate.AssessmentOptions{Views: cfg.ViewNames, ScanSpecialValues: cfg.ScanSpecialValues}, progress)
			})
			if e != nil {
				return analysisResult{}, e
			}
		}
		if ctx.Err() != nil {
			return analysisResult{}, ctx.Err()
		}
		if report.Scope != nil {
			if src.DBType == "sqlserver" && src.SelectedSchema != "" {
				report.Scope.SourceSchema = src.SelectedSchema
			} else if report.Scope.SourceSchema == "" {
				report.Scope.SourceSchema = cfg.SrcDatabase
			}
			report.Scope.Mode, report.Scope.Content = cfg.MigrateMode, cfg.MigrateContent
		}
		redactAssessmentReport(&report, w)
		count := report.Counts
		progress("汇总检查结果", count.Total, count.Total)
		outcome := "passed"
		switch {
		case count.Blocked > 0:
			outcome = "blocked"
		case count.Warning > 0:
			outcome = "warning"
		case count.Unchecked > 0 || count.Passed == 0:
			outcome = "incomplete"
		}
		return analysisResult{
			Report: report, Outcome: outcome,
			Summary: assessmentHistorySummary(report),
		}, nil
	}
	return w, nil
}

func assessmentHistorySummary(report datamigrate.AssessmentReport) string {
	c := report.Counts
	items := fmt.Sprintf("共 %d 项，通过 %d，告警 %d，阻止 %d，未检查 %d", c.Total, c.Passed, c.Warning, c.Blocked, c.Unchecked)
	var tables string
	if t := report.TableSummary; t != nil {
		tables = fmt.Sprintf("共 %d 张表，涉及风险或未核实 %d 张，受阻 %d 张。", t.Total, t.Affected, t.Blocked)
	}
	switch report.TaskImpact {
	case "no_match":
		tables = "没有匹配的源表。"
	case "unknown":
		tables = "表级检查未完成。"
	case "blocked":
		tables = "任务受阻。" + tables
	case "all_blocked":
		tables = "全部表受阻。" + tables
	case "partial":
		tables = "部分表受阻。" + tables
	}
	return tables + items
}

func redactAssessmentReport(report *datamigrate.AssessmentReport, w analysisWork) {
	redact := func(s string) string {
		if s == "" {
			return ""
		}
		return analysisError(errors.New(s), w)
	}
	for i := range report.Items {
		f := &report.Items[i]
		if f.Status != "passed" {
			f.Reason, f.Suggestion = redact(f.Reason), redact(f.Suggestion)
		}
		for j := range f.Details {
			d := &f.Details[j]
			d.Reason, d.Suggestion = redact(d.Reason), redact(d.Suggestion)
		}
	}
	for i := range report.Evidence {
		e := &report.Evidence[i]
		e.Reason = redact(e.Reason)
	}
	for i := range report.Coverage {
		c := &report.Coverage[i]
		c.Reason = redact(c.Reason)
	}
}
