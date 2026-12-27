package handler

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"dbgold/datamigrate"
	"dbgold/store"
	"github.com/xuri/excelize/v2"
)

func assessmentExcel(job *store.AnalysisJob) (*excelize.File, error) {
	var report datamigrate.AssessmentReport
	if json.Unmarshal([]byte(job.ReportJSON), &report) != nil {
		return nil, errors.New("无法读取评估报告")
	}
	return assessmentWorkbook(job, &report, nil)
}

var assessmentStatusLabels = map[string]string{"passed": "通过", "blocked": "阻止", "warning": "告警", "unchecked": "未检查"}

func assessmentWorkbook(job *store.AnalysisJob, report *datamigrate.AssessmentReport, filter *assessmentExportRequest) (*excelize.File, error) {
	var cfg assessmentConfig
	if json.Unmarshal([]byte(job.ConfigJSON), &cfg) != nil {
		return nil, errors.New("无法读取评估配置")
	}
	if cfg.Scope != nil {
		cfg.SourceCatalog, cfg.TargetCatalog = cfg.Scope.SourceCatalog, cfg.Scope.TargetCatalog
		cfg.SrcDatabase, cfg.TargetSchema = cfg.Scope.SourceSchema, cfg.Scope.TargetSchema
	} else if report.Scope != nil {
		cfg.SrcDatabase = cmp.Or(report.Scope.SourceSchema, cfg.SrcDatabase)
		cfg.TargetSchema = cmp.Or(report.Scope.TargetSchema, cfg.TargetSchema)
	}
	mode := map[string]string{"all": "全部表", "include": "仅迁移指定表", "exclude": "排除指定表"}[cfg.MigrateMode]
	content := map[string]string{"both": "表结构及数据", "schema_only": "仅表结构", "data_only": "仅数据"}[cfg.MigrateContent]
	options := []string{}
	if cfg.LowerCaseNames {
		options = append(options, "转小写")
	}
	if cfg.OverwriteExisting {
		options = append(options, "覆盖重建")
	}
	if cfg.CharInLength {
		options = append(options, "字符长度")
	}
	if cfg.UseNvarchar2 {
		options = append(options, "NVARCHAR")
	}
	if factor := effectiveCharLengthMultiplier(cfg.CharLengthMultiplier); factor > 1 {
		types := "VARCHAR"
		if cfg.ScaleFixedChar {
			types += " 和 CHAR"
		}
		options = append(options, fmt.Sprintf("%s 长度放大至 %g 倍", types, factor))
	}
	if cfg.ChangeOwner != nil && *cfg.ChangeOwner {
		options = append(options, "移交所有权")
	}
	if cfg.Distributed {
		options = append(options, "分布式")
	}
	if cfg.ScanSpecialValues {
		options = append(options, "特殊值扫描")
	}
	if cfg.MigrateRoutines != nil && *cfg.MigrateRoutines {
		options = append(options, "例程")
	}
	if cfg.MigrateTriggers != nil && *cfg.MigrateTriggers {
		options = append(options, "触发器")
	}
	if cfg.MongoWriteMode != "" {
		options = append(options, "MongoDB "+cfg.MongoWriteMode)
		content = "源表数据写入集合"
	}
	endpoint := func(label, product, catalog, scope string) string {
		if cfg.Scope != nil && scope != "" {
			if catalog != "" {
				catalog += " / "
			}
			catalog += "Schema " + scope
		} else if scope != "" && scope != catalog {
			catalog += " / " + scope
		}
		return fmt.Sprintf("%s (%s) · %s", label, product, catalog)
	}
	summary := [][]string{
		{"迁移兼容性评估", "检查结果"},
		{"任务编号", job.JobID}, {"评估时间", job.CreatedAt.Format("2006-01-02 15:04:05")},
		{"源端", endpoint(job.SourceName, job.SourceType, cfg.SourceCatalog, cfg.SrcDatabase)},
		{"目标端", endpoint(job.TargetName, job.TargetType, cfg.TargetCatalog, cfg.TargetSchema)},
		{"检查范围", strings.TrimSpace(mode + " " + cfg.TableFilter)}, {"迁移内容", content}, {"迁移选项", strings.Join(options, "、")},
		{"指定视图", strings.Join(cfg.ViewNames, "、")}, {"结论", job.Summary},
		{"检查说明", "未检查项缺少充分证据，需单独核实。正式迁移将重新预检。"},
	}
	for _, note := range report.Notes {
		summary = append(summary, []string{"检查边界", note})
	}
	if report.ReportVersion != 0 {
		impact := map[string]string{
			"blocked": "任务受阻", "no_match": "无匹配表", "all_blocked": "全部表受阻",
			"partial": "部分表受阻", "unknown": "任务影响待确认", "clear": "未发现任务级阻止项",
		}
		summary = append(summary, []string{"任务影响", cmp.Or(impact[report.TaskImpact], "任务影响待确认")})
		tables := "未完成表级检查"
		if t := report.TableSummary; t != nil {
			tables = fmt.Sprintf("共 %d 张，涉及风险 %d 张，其中明确受阻 %d 张。风险包含告警和未检查项。", t.Total, t.Affected, t.Blocked)
		}
		summary = append(summary, []string{"逻辑表统计", tables})
		kinds := map[string]string{
			"table": "表", "column": "字段", "values": "特殊值", "constraint": "约束",
			"primary_key": "主键", "index": "索引", "foreign_key": "外键", "check": "检查约束",
			"sequence": "序列", "trigger": "触发器",
		}
		states := map[string]string{
			"scope": "范围说明", "checked": "已检查", "skipped": "已跳过", "failed": "检查失败", "unsupported": "不支持",
			"disabled": "未启用", "not_applicable": "不适用", "unchecked": "未检查",
		}
		for _, x := range report.Coverage {
			summary = append(summary, []string{"检查范围 · " + cmp.Or(kinds[x.Kind], x.Kind), cmp.Or(states[x.Status], x.Status) + " · " + x.Reason})
		}
	}
	sheets := []string{"风险清单", "全部检查"}
	if filter != nil {
		summary = append(summary,
			[]string{"筛选条件", fmt.Sprintf("风险等级 %s · 对象类型 %s · 关键字 %s", cmp.Or(assessmentStatusLabels[filter.Status], "全部"), cmp.Or(filter.Kind, "全部"), cmp.Or(strings.TrimSpace(filter.Keyword), "无"))},
			[]string{"匹配数", fmt.Sprintf("%d 项（概览统计仍为完整报告）", len(report.Items))})
		sheets = []string{"整改清单"}
	}
	headers := []string{"检查类别", "对象类型", "对象名称", "源表", "字段", "目标对象", "状态", "原因或检查结果", "处理建议"}
	widths := []float64{18, 20, 25, 24, 24, 24, 12, 60, 52}
	if report.ReportVersion != 0 {
		headers = append(headers, "影响范围", "逐项整改说明")
		widths = append(widths, 14, 80)
	}
	impacts := map[string]string{"table": "整表", "task": "任务", "object": "对象"}
	return assessmentSheets(summary, sheets, widths, func(sheet string, write writeAssessmentRow) error {
		if err := write(headers...); err != nil {
			return err
		}
		for _, x := range report.Items {
			if sheet == "风险清单" && x.Status == "passed" {
				continue
			}
			row := []string{x.Group, x.Kind, x.Name, x.Table, x.Column, x.Target, assessmentStatusLabels[x.Status], x.Reason, x.Suggestion}
			if report.ReportVersion != 0 {
				var details []string
				for _, d := range x.Details {
					line := assessmentStatusLabels[d.Status]
					if d.SourceType != "" || d.TargetType != "" {
						line += " · " + cmp.Or(d.SourceType, "—") + " → " + cmp.Or(d.TargetType, "—")
					}
					details = append(details, strings.TrimSpace(line+" "+d.Reason+" "+d.Suggestion))
				}
				row = append(row, impacts[x.Impact], strings.Join(details, "\n"))
			}
			if err := write(row...); err != nil {
				return err
			}
		}
		return nil
	})
}

func comparisonExcel(result *assessmentComparison) (*excelize.File, error) {
	labels := map[string]string{"added": "新增", "persistent": "仍存在", "resolved": "已解决", "unverified": "未复核", "unclassified": "本次发现"}
	base := map[string]string{"first": "首次评估", "previous": "上次评估"}
	const dateFormat = "2006-01-02 15:04:05 Z07:00"
	counts := result.Counts
	summary := [][]string{
		{"评估差异", "检查结果"},
		{"对比方式", base[result.Base]},
		{"基准任务", result.Baseline.JobID}, {"基准时间", result.Baseline.CreatedAt.Format(dateFormat)},
		{"本次任务", result.Current.JobID}, {"本次时间", result.Current.CreatedAt.Format(dateFormat)},
		{"新增", strconv.Itoa(counts.Added)}, {"仍存在", strconv.Itoa(counts.Persistent)},
		{"已解决", strconv.Itoa(counts.Resolved)}, {"未复核", strconv.Itoa(counts.Unverified)},
		{"本次发现", strconv.Itoa(counts.Unclassified)},
	}
	if result.Message != "" {
		summary = append(summary, []string{"对比说明", result.Message})
	}
	return assessmentSheets(summary, []string{"复评差异"}, []float64{16, 18, 25, 25, 24, 24, 25, 14, 14, 80}, func(_ string, write writeAssessmentRow) error {
		if err := write("变化", "对象类型", "对象名称", "源表", "字段", "目标对象", "规则", "基准状态", "本次状态", "原因"); err != nil {
			return err
		}
		for _, x := range result.Items {
			if err := write(labels[x.Change], x.Kind, x.Name, x.Table, x.Column, x.Target, x.RuleID, cmp.Or(assessmentStatusLabels[x.Before], "—"), cmp.Or(assessmentStatusLabels[x.After], "—"), x.Reason); err != nil {
				return err
			}
		}
		return nil
	})
}

type writeAssessmentRow func(...string) error

func assessmentSheets(summary [][]string, sheets []string, detailWidths []float64, writeDetails func(string, writeAssessmentRow) error) (*excelize.File, error) {
	f := excelize.NewFile()
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
		}
	}()
	const overview = "评估概览"
	if err := f.SetSheetName("Sheet1", overview); err != nil {
		return nil, err
	}
	header, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true, Color: "FFFFFF"}, Fill: excelize.Fill{Type: "pattern", Pattern: 1, Color: []string{"214B75"}}})
	if err != nil {
		return nil, err
	}
	body, err := f.NewStyle(&excelize.Style{Alignment: &excelize.Alignment{Vertical: "center", WrapText: true}})
	if err != nil {
		return nil, err
	}
	for _, sheet := range append([]string{overview}, sheets...) {
		widths := detailWidths
		if sheet == overview {
			widths = []float64{24, 100}
		} else if _, err = f.NewSheet(sheet); err != nil {
			return nil, err
		}
		w, e := f.NewStreamWriter(sheet)
		if e != nil {
			return nil, e
		}
		for i, width := range widths {
			if e = w.SetColWidth(i+1, i+1, width); e != nil {
				return nil, e
			}
		}
		if e = w.SetPanes(&excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"}); e != nil {
			return nil, e
		}
		row := 0
		write := func(values ...string) error {
			row++
			cells := make([]any, len(values))
			style := body
			if row == 1 {
				style = header
			}
			lines := 2
			for i, v := range values {
				// Streamed string values never become Excel formulas.
				cells[i] = excelize.Cell{StyleID: style, Value: v}
				n := 0
				for segment := range strings.SplitSeq(v, "\n") {
					n += 1 + 2*utf8.RuneCountInString(segment)/int(widths[i])
				}
				lines = max(lines, n)
			}
			return w.SetRow(fmt.Sprintf("A%d", row), cells, excelize.RowOpts{Height: min(float64(lines*18), 400)})
		}
		if sheet == overview {
			for _, r := range summary {
				if e = write(r...); e != nil {
					return nil, e
				}
			}
		} else if e = writeDetails(sheet, write); e != nil {
			return nil, e
		}
		if e = w.Flush(); e != nil {
			return nil, e
		}
	}
	ok = true
	return f, nil
}
