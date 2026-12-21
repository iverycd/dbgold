package datamigrate

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/valueconv"
)

type oracleGaussSequenceReader interface {
	GetOracleGaussSequences(context.Context, []string) ([]source.SequenceInfo, error)
}

type oracleGaussSequenceWriter interface {
	PrepareOracleGaussSequence(context.Context, source.SequenceInfo, string) ([]dialect.Statement, int64, error)
	ExecuteOracleGaussSequence(context.Context, source.SequenceInfo, []dialect.Statement) error
}

func (m *Migrator) calibrateOracleGaussSequences() bool {
	return (m.cfg.Content == "" || m.cfg.Content == "both") && m.isOracleGaussCopy()
}

// Share source metadata between the repair inventory and post-DDL. Only the
// target reads depend on the completed copy and must be repeated on each retry.
func (m *Migrator) migrationSequences(ctx context.Context, selected, eligible map[string]bool) ([]source.SequenceInfo, error) {
	if !m.calibrateOracleGaussSequences() {
		return m.reader.GetSequences(ctx)
	}
	read := func(ctx context.Context, tables []string) ([]source.SequenceInfo, error) {
		if r, ok := m.reader.(oracleGaussSequenceReader); ok {
			return r.GetOracleGaussSequences(ctx, tables)
		}
		return m.reader.GetSequences(ctx)
	}
	m.sourceDDLCache.mu.Lock()
	defer m.sourceDDLCache.mu.Unlock()
	seqs, err := cachedTableMetadata(ctx, m.sourceDDLCache.sequences, slices.Sorted(maps.Keys(selected)), eligible, read,
		func(s *source.SequenceInfo) string { return s.TableName })
	if err != nil {
		return nil, err
	}
	for i := range seqs {
		var info source.OracleGaussSequence
		if seqs[i].OracleGauss != nil {
			info = *seqs[i].OracleGauss
		}
		info.Distributed = m.cfg.Distributed
		info.ChangeOwner = m.cfg.ChangeOwner && m.cfg.TargetSchema != ""
		seqs[i].OracleGauss = &info
	}
	return seqs, nil
}

func (m *Migrator) installOracleGaussSequence(ctx context.Context, report *MigrationReport, seq source.SequenceInfo, owner string) (string, error) {
	w, ok := m.writer.(oracleGaussSequenceWriter)
	if !ok {
		return "", fmt.Errorf("目标 GaussDB 不支持自增序列校准")
	}
	ss, start, prepareErr := w.PrepareOracleGaussSequence(ctx, seq, owner)
	if prepareErr != nil {
		// Keep the generated binding for review, never execute it on a failed
		// preparation. Automatic repair will re-read the target and plan again.
		ss = m.writer.Dialect().SequenceStatements(m.cfg.TargetSchema, seq, owner)
	}
	err := m.captureSequenceCall(ctx, seq, ss, func(c context.Context) error {
		if prepareErr != nil {
			return prepareErr
		}
		return w.ExecuteOracleGaussSequence(c, seq, ss)
	})
	if reason := seq.OracleGauss.ReadError; reason != "" && ctx.Err() == nil {
		msg := fmt.Sprintf("无法读取 Oracle 序列 %s 的 LAST_NUMBER：%s", seq.OracleGauss.Name, reason)
		if err == nil {
			msg += fmt.Sprintf("。已按目标表数据和已有序列进度校准，下一值为 %d，可能重用源表已删除记录的编号", start)
		}
		report.Warnings = append(report.Warnings, valueconv.MigrationWarning{
			Table: seq.TableName, Column: seq.ColumnName, Reason: msg, Count: 1,
		})
		m.log.Warnf("%s.%s：%s", seq.TableName, seq.ColumnName, msg)
	}
	if prepareErr != nil {
		return "", err
	}
	if err == nil {
		action := "保留已有进度"
		for _, s := range ss {
			switch {
			case strings.HasPrefix(s.SQL, "CREATE SEQUENCE "):
				action = "新建序列"
			case strings.HasPrefix(s.SQL, "SELECT setval("):
				action = "推进已有序列"
			}
		}
		m.log.Indexf("自增校准 [%s.%s] %s，下一值为 %d", seq.TableName, seq.ColumnName, action, start)
	}
	return dialect.JoinSQL(ss), err
}
