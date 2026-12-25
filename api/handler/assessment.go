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
	SrcConnID         uint     `json:"src_conn_id"`
	DstConnID         uint     `json:"dst_conn_id"`
	SrcDatabase       string   `json:"src_database"`
	TargetSchema      string   `json:"target_schema"`
	SourceCatalog     string   `json:"source_catalog"`
	TargetCatalog     string   `json:"target_catalog"`
	MigrateMode       string   `json:"migrate_mode"`
	TableFilter       string   `json:"table_filter"`
	MigrateContent    string   `json:"migrate_content"`
	LowerCaseNames    bool     `json:"lower_case_names"`
	CharInLength      bool     `json:"char_in_length"`
	UseNvarchar2      bool     `json:"use_nvarchar2"`
	ChangeOwner       *bool    `json:"change_owner,omitempty"`
	Distributed       bool     `json:"distributed"`
	MigrateTriggers   *bool    `json:"migrate_triggers,omitempty"`
	MigrateRoutines   *bool    `json:"migrate_routines,omitempty"`
	OverwriteExisting bool     `json:"overwrite_existing"`
	MongoWriteMode    string   `json:"mongo_write_mode,omitempty"`
	ViewNames         []string `json:"view_names,omitempty"`
	ScanSpecialValues bool     `json:"scan_special_values,omitempty"`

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
	if dst.DBType == "gbase8a" {
		return w, errors.New("GBase 8a 暂不支持独立迁移评估，请在表迁移中使用预检")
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
		for i := range report.Items {
			f := &report.Items[i]
			if f.Status != "passed" {
				f.Reason = analysisError(errors.New(f.Reason), w)
				f.Suggestion = analysisError(errors.New(f.Suggestion), w)
			}
		}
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
			Summary: fmt.Sprintf("共 %d 项，通过 %d，告警 %d，阻止 %d，未检查 %d", count.Total, count.Passed, count.Warning, count.Blocked, count.Unchecked),
		}, nil
	}
	return w, nil
}
