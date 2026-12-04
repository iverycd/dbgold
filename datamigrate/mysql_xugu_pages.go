package datamigrate

import (
	"context"
	"errors"
)

const xuguDefaultCopyPageSize = 2000

type mysqlXuguTransactionLimiter interface {
	MySQLXuguTransactionLimit(context.Context) (int, error)
}

// Resolve the effective source page before reads start. Every page is still
// written in one transaction, even if its rows require several SQL commands.
func (m *Migrator) prepareMySQLXuguPageSize(ctx context.Context) bool {
	m.xuguPageSize = 0
	if !m.isMySQLXugu() || m.cfg.Content == "schema_only" || m.cfg.objectMode() || len(m.cfg.ViewNames) > 0 {
		return true
	}
	requested := m.cfg.PageSize
	if requested <= 0 {
		requested = xuguDefaultCopyPageSize
	}
	if ctx.Err() != nil {
		return false
	}
	limiter, ok := m.writer.(mysqlXuguTransactionLimiter)
	var limit int
	var err error
	if ok {
		limit, err = limiter.MySQLXuguTransactionLimit(ctx)
	} else {
		err = errors.New("目标 Writer 无法读取 max_trans_modify")
	}
	if ctx.Err() != nil || m.stopMigrationTask(ctx, err) {
		return false
	}
	m.xuguPageSize = requested
	if err != nil {
		m.xuguPageSize = min(requested, xuguDefaultCopyPageSize)
		m.log.Warnf("无法确认虚谷事务变更行数上限，每批按 %d 行执行（请求 %d 行）：%v", m.xuguPageSize, requested, err)
	} else {
		if limit > 0 {
			m.xuguPageSize = min(requested, limit)
		}
		m.log.Infof("虚谷每批行数：请求 %d 行，实际 %d 行，目标 max_trans_modify=%d", requested, m.xuguPageSize, limit)
	}
	return true
}

func (m *Migrator) copyPageSize() int {
	if m.xuguPageSize > 0 {
		return m.xuguPageSize
	}
	return m.cfg.PageSize
}
