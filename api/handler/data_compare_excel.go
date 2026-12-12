package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"dbgold/datamigrate/validation"
	"dbgold/store"
	"github.com/xuri/excelize/v2"
)

func compareValueText(v *validation.ValueSummary) string {
	if v == nil {
		return "（无此行）"
	}
	if v.Null {
		return "NULL"
	}
	if v.SHA256 != "" {
		return fmt.Sprintf("%s · %d 字节 · SHA-256 %s", v.Text, v.Length, v.SHA256)
	}
	// Older persisted reports may not carry the current value limit.
	if utf8.RuneCountInString(v.Text) > 256 {
		return string([]rune(v.Text)[:256]) + fmt.Sprintf("…（已截断，原值 %d 字节）", max(v.Length, int64(len(v.Text))))
	}
	if v.Truncated {
		return v.Text + fmt.Sprintf("…（已截断，原值 %d 字节）", v.Length)
	}
	if v.Text == "" {
		return "（空字符串）"
	}
	return v.Text
}

func dataCompareExcel(job *store.AnalysisJob) (*excelize.File, error) {
	var report compareReport
	var cfg compareConfig
	if json.Unmarshal([]byte(job.ReportJSON), &report) != nil || json.Unmarshal([]byte(job.ConfigJSON), &cfg) != nil {
		return nil, errors.New("数据比对报告无法读取")
	}
	f := excelize.NewFile()
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
		}
	}()
	if err := f.SetSheetName("Sheet1", "概览"); err != nil {
		return nil, err
	}
	header, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true, Color: "FFFFFF"}, Fill: excelize.Fill{Type: "pattern", Pattern: 1, Color: []string{"27466E"}}})
	if err != nil {
		return nil, err
	}
	body, err := f.NewStyle(&excelize.Style{Alignment: &excelize.Alignment{Vertical: "center", WrapText: true}})
	if err != nil {
		return nil, err
	}
	summary, stats, samples, fields, leaves := "概览", "表统计", "差异样例", "字段映射", "分区明细"
	type sheet struct {
		name    string
		columns []string
		widths  []float64
	}
	sheets := []sheet{
		{summary, []string{"数据比对", "结果"}, []float64{24, 92}},
		{stats, []string{"源表", "目标表 / 集合", "结论", "源行数", "目标行数 / 文档数", "目标缺失", "目标多余", "字段变化行", "重复主键", "耗时（毫秒）", "说明", "错误", "样例数", "样例说明"}, []float64{30, 30, 18, 18, 24, 16, 16, 16, 16, 18, 48, 60, 12, 44}},
		{samples, []string{"源表", "目标表", "样例编号", "差异类型", "主键", "源列", "目标列", "源值", "目标值", "主键摘要", "行摘要"}, []float64{26, 26, 12, 18, 32, 24, 24, 52, 52, 34, 34}},
		{fields, []string{"源表", "目标表", "源列", "目标列", "比对方式"}, []float64{30, 30, 30, 30, 24}},
		{leaves, []string{"源表", "目标表", "源分区", "目标分区", "源行数", "目标行数", "结论"}, []float64{30, 30, 36, 36, 18, 18, 14}},
	}
	rows := map[string]int{}
	// Write user-controlled names and values as strings, including leading "=".
	put := func(name string, values ...any) {
		if err != nil {
			return
		}
		rows[name]++
		for i, v := range values {
			cell, e := excelize.CoordinatesToCellName(i+1, rows[name])
			if e != nil {
				err = e
				return
			}
			switch x := v.(type) {
			case int64:
				if x > 999999999999999 {
					err = f.SetCellStr(name, cell, strconv.FormatInt(x, 10))
				} else {
					err = f.SetCellValue(name, cell, x)
				}
			case int:
				err = f.SetCellValue(name, cell, x)
			default:
				err = f.SetCellStr(name, cell, fmt.Sprint(v))
			}
			if err != nil {
				return
			}
		}
	}
	for _, s := range sheets {
		if s.name != summary {
			if _, err = f.NewSheet(s.name); err != nil {
				return nil, err
			}
		}
		headers := make([]any, len(s.columns))
		for i, v := range s.columns {
			headers[i] = v
		}
		put(s.name, headers...)
		if err != nil {
			return nil, err
		}
		for i, w := range s.widths {
			col, _ := excelize.ColumnNumberToName(i + 1)
			if err = f.SetColWidth(s.name, col, col, w); err != nil {
				return nil, err
			}
		}
		end, _ := excelize.CoordinatesToCellName(len(headers), 1)
		if err = f.SetCellStyle(s.name, "A1", end, header); err != nil {
			return nil, err
		}
		if err = f.SetPanes(s.name, &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"}); err != nil {
			return nil, err
		}
	}
	mode := "全量内容"
	if cfg.Mode == "count" {
		mode = "精确行数 / 文档数（未核对内容）"
	}
	endpoint := func(name string, ep compareEndpoint) string {
		if ep.Namespace == ep.Catalog || ep.Catalog == "" {
			return name + " / " + ep.Namespace
		}
		return name + " / " + ep.Catalog + " / " + ep.Namespace
	}
	put(summary, "任务编号", job.JobID)
	put(summary, "源端", endpoint(job.SourceName, cfg.Source))
	put(summary, "目标端", endpoint(job.TargetName, cfg.Target))
	put(summary, "模式", mode)
	put(summary, "范围", map[string]string{"all": "全部源表", "include": "指定源表", "exclude": "排除指定源表"}[cfg.Scope])
	put(summary, "提交时间", job.CreatedAt.Format("2006-01-02 15:04:05"))
	if job.ParentID != "" {
		put(summary, "原比对任务", job.ParentID)
	}
	if cfg.MigrationID != "" {
		put(summary, "来源迁移任务", cfg.MigrationID)
	}
	if len(cfg.ExcludedTables) > 0 {
		put(summary, "沿用迁移排除表", strings.Join(cfg.ExcludedTables, "、"))
	}
	put(summary, "表总数", report.Total)
	put(summary, "一致", report.Passed)
	put(summary, "差异", report.Mismatch)
	put(summary, "无法比对", report.Incomplete)
	put(summary, "耗时（毫秒）", report.DurationMS)
	put(summary, "范围说明", "仅比较读取时两端已有数据。历史追加前的原值不从本次结果扣除。两端未停写时可能出现差异。")
	put(summary, "样例说明", "每表最多 20 条差异样例，每个字段单独一行。长文本最多展示 256 个字符，二进制仅展示长度和摘要。")
	put(summary, "统计说明", "缺失、多余、字段变化行和重复主键仅在完成全量内容扫描后有效。无法比对的行数可能为部分结果。")
	for _, t := range report.Tables {
		status := "无法比对"
		if t.Status == validation.StatusPassed {
			status = "一致"
		} else if t.Status == validation.StatusMismatch {
			status = "差异"
		}
		extra := []any{"", "", "", ""}
		if cfg.Mode == "content" && status != "无法比对" {
			extra = []any{t.MissingRows, t.ExtraRows, t.ChangedRows, t.DuplicateKeys}
		}
		n := min(20, len(t.Samples))
		sampleNote := ""
		if n == 20 {
			sampleNote = "已达 20 条样例上限，请以表统计为准"
		}
		put(stats, t.SourceTable, t.TargetTable, status, t.SourceRows, t.TargetRows, extra[0], extra[1], extra[2], extra[3], t.DurationMS, t.Note, t.Error, n, sampleNote)
		for _, name := range slices.Sorted(maps.Keys(t.Columns)) {
			label := "比对"
			if slices.Contains(t.PrimaryKey, name) {
				label = "主键"
			}
			put(fields, t.SourceTable, t.TargetTable, name, t.Columns[name], label)
		}
		for _, name := range t.IgnoreSource {
			put(fields, t.SourceTable, t.TargetTable, name, "", "忽略源列")
		}
		for _, name := range t.IgnoreTarget {
			put(fields, t.SourceTable, t.TargetTable, "", name, "忽略目标列")
		}
		for _, p := range t.Leaves {
			status := "一致"
			if p.SourceRows != p.TargetRows {
				status = "差异"
			}
			put(leaves, t.SourceTable, t.TargetTable, p.Source, p.Target, p.SourceRows, p.TargetRows, status)
		}
		for i, s := range t.Samples[:n] {
			kind := map[string]string{"missing": "目标缺失", "extra": "目标多余", "changed": "字段变化", "duplicate_key": "重复主键"}[s.Type]
			var keys []string
			for _, name := range slices.Sorted(maps.Keys(s.Key)) {
				v := s.Key[name]
				keys = append(keys, name+"="+compareValueText(&v))
			}
			key := strings.Join(keys, "，")
			if len(s.Fields) == 0 {
				put(samples, t.SourceTable, t.TargetTable, i+1, kind, key, "", "", "", "", s.KeyHash, s.RowHash)
			}
			for _, field := range s.Fields {
				put(samples, t.SourceTable, t.TargetTable, i+1, kind, key, field.Column, t.Columns[field.Column], compareValueText(field.Source), compareValueText(field.Target), s.KeyHash, s.RowHash)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	for _, s := range sheets {
		if rows[s.name] <= 1 {
			continue
		}
		end, _ := excelize.CoordinatesToCellName(len(s.columns), rows[s.name])
		if err = f.SetCellStyle(s.name, "A2", end, body); err != nil {
			return nil, err
		}
		if s.name != summary {
			if err = f.AutoFilter(s.name, "A1:"+end, []excelize.AutoFilterOptions{}); err != nil {
				return nil, err
			}
		}
	}
	ok = true
	return f, nil
}
