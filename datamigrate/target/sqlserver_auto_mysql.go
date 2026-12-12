package target

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
)

// Data-only jobs never add AUTO_INCREMENT to an existing destination.
func (w *MySQLWriter) SQLServerMySQLHasAutoIncrement(ctx context.Context, s source.SequenceInfo) (bool, error) {
	schema, err := ResolveRepairSchema(ctx, w)
	if err != nil {
		return false, err
	}
	var extra string
	err = w.db.QueryRowContext(ctx, "SELECT EXTRA FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? AND COLUMN_NAME=?", schema, s.TableName, s.ColumnName).Scan(&extra)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return strings.Contains(strings.ToLower(extra), "auto_increment"), err
}

// A retry uses the frozen source identity but must check the live server's
// progression again, even for a ledger created by an earlier release.
func (w *MySQLWriter) sqlServerMySQLRecoverySequence(ctx context.Context, s source.SequenceInfo) (source.SequenceInfo, error) {
	if s.Unsupported != "" {
		return s, fmt.Errorf("%s", s.Unsupported)
	}
	next, err := dialect.SQLServerMySQLIdentityNext(s.IdentityInfo)
	if err != nil {
		return s, err
	}
	_, _, unit, err := w.SQLServerMySQLProfile(ctx)
	if err != nil {
		return s, err
	}
	if !unit {
		return s, fmt.Errorf("目标服务器自增步长或偏移不为 1，无法等价校准 SQL Server IDENTITY")
	}
	s.StartValue, s.StartValueText = next, fmt.Sprint(next)
	return s, nil
}
