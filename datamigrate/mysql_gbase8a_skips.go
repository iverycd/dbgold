package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"dbgold/datamigrate/target"
	"dbgold/datamigrate/valueconv"
)

// GBase8aSkippedRow uses source names and exact decimal strings. Row is the
// one-based position in this run's source leaf stream (table if unpartitioned).
type GBase8aSkippedRow struct {
	Table     string            `json:"table"`
	Partition string            `json:"partition,omitempty"`
	Row       int64             `json:"row"`
	Values    map[string]string `json:"values"`
	Key       map[string]string `json:"key,omitempty"`
}

// GBase8aSkipWarning permits only differences explained by the per-leaf
// verification. Preserve the real mismatches in the report and its exports.
func (r MigrationReport) GBase8aSkipWarning() string {
	p := r.PartitionMigration
	if r.Data.Incomplete == 0 || p == nil || (p.SourceType != "mysql" && p.SourceType != "oracle" && p.SourceType != "postgres") || p.TargetType != "gbase8a" {
		return ""
	}
	if !p.Ready || !p.CanStart || p.FatalError != "" || len(r.RowCounts) != len(p.Tables) ||
		r.Data.Total != len(p.Tables) || r.Data.Success+r.Data.Incomplete != r.Data.Total {
		return ""
	}
	counts := make(map[string]TableRowCount, len(r.RowCounts))
	for _, count := range r.RowCounts {
		counts[count.Table] = count
	}
	var skipped int64
	affected := make(map[string]bool)
	for _, t := range p.Tables {
		if t == nil || t.Error != "" || t.SkipDetailsIncomplete {
			return ""
		}
		c, ok := counts[t.TargetTable]
		if !ok || c.Dst != t.CommittedRows || c.Src-c.Dst != t.SkippedRows {
			return ""
		}
		delete(counts, t.TargetTable)
		if t.SkippedRows == 0 {
			if !c.Match || t.Status != "succeeded" {
				return ""
			}
			continue
		}
		if t.SkippedRows < 0 || c.Match || t.Status != "incomplete" || t.CommittedRows <= 0 {
			return ""
		}
		skipped += t.SkippedRows
		affected[t.SourceTable] = true
	}
	if skipped == 0 || len(affected) != r.Data.Incomplete {
		return ""
	}
	for _, issue := range r.DataIssues {
		if issue.Kind != rowCountMismatch || !affected[issue.Table] {
			return ""
		}
	}
	// The receiver is a copy. Test every other failure category unchanged.
	r.PartitionMigration, r.RowCounts = nil, nil
	if r.hasFailures() {
		return ""
	}
	return fmt.Sprintf("%d 张表因整数越界共跳过 %d 行，数据不完整，请查看迁移报告", len(affected), skipped)
}

func (t *gbase8aTable) skippedRow(leaf string, position int64, row []any, overflow []int) GBase8aSkippedRow {
	detail := GBase8aSkippedRow{
		Table: t.result.SourceTable, Partition: leaf, Row: position,
		Values: make(map[string]string, len(overflow)),
	}
	for _, i := range overflow {
		detail.Values[t.columns[i].Name] = valueconv.OracleText(row[i])
	}
	if len(t.primary) > 0 {
		detail.Key = make(map[string]string, len(t.primary))
		for _, i := range t.primary {
			col := t.columns[i]
			switch strings.ToLower(col.DataType) {
			case "binary", "varbinary", "bit", "blob", "tinyblob", "mediumblob", "longblob":
				detail.Key[col.Name] = fmt.Sprintf("0x%X", row[i])
			default:
				detail.Key[col.Name] = valueconv.OracleText(row[i])
			}
		}
	}
	return detail
}

func (m *Migrator) writeGBase8aPage(ctx context.Context, w gbase8aDataTarget, t *gbase8aTable, leaf string, offset int64, rows [][]any) (int64, int64, error) {
	p := t.result
	var pending []GBase8aSkippedRow
	var skipped int64
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		batch := pending
		pending = nil // never retry a failed save, or overwrite retained samples
		if m.cfg.SaveGBase8aSkippedRows == nil {
			p.SkippedDetails = append(p.SkippedDetails, batch...)
		} else if err := m.cfg.SaveGBase8aSkippedRows(ctx, batch); err != nil {
			p.SkipDetailsIncomplete = true
			return fmt.Errorf("保存整数越界跳行明细失败: %w", err)
		}
		return nil
	}
	hooks := target.GBase8aBatchHooks{
		Committed: MetricsFromContext(ctx).committed,
		Skip: func(i int, overflow []int) error {
			detail := t.skippedRow(leaf, offset+int64(i)+1, rows[i], overflow)
			skipped++
			if len(p.SkippedSamples) < 3 {
				p.SkippedSamples = append(p.SkippedSamples, detail)
			}
			pending = append(pending, detail)
			if len(pending) >= 250 {
				return flush()
			}
			return nil
		},
	}
	n, err := w.CopyGBase8aBatchWithHooks(ctx, p.TargetTable, t.names, t.types, rows, hooks)
	return n, skipped, errors.Join(err, flush())
}
