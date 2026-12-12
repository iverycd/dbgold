package target

import (
	"context"
	"database/sql"
	"fmt"

	"dbgold/datamigrate/source"
)

// SQLServerMySQLProfile reads session settings once for the current job.
// Non-unit server increments cannot reproduce a per-column SQL Server identity.
func (w *MySQLWriter) SQLServerMySQLProfile(ctx context.Context) (string, bool, bool, error) {
	var version string
	var lower, step, offset int
	err := w.db.QueryRowContext(ctx, "SELECT VERSION(),@@lower_case_table_names,@@SESSION.auto_increment_increment,@@SESSION.auto_increment_offset").Scan(&version, &lower, &step, &offset)
	return version, lower != 0, step == 1 && offset == 1, err
}

// Inspect only the destination of this append. Existing constraints are
// enforced by MySQL, including when the user has selected individual tables.
func (w *MySQLWriter) SQLServerMySQLAppendColumns(ctx context.Context, table string) ([]source.ColumnInfo, error) {
	if err := w.CheckSQLServerMySQLLoad(ctx, table); err != nil {
		return nil, err
	}
	return inspectColumns(ctx, w, table)
}

func (w *MySQLWriter) CheckSQLServerMySQLLoad(ctx context.Context, table string) error {
	return w.CheckMySQLLoad(ctx, table)
}

// INSERT triggers can rewrite values or write to other tables. Check only
// the table being loaded, including before a recovery could truncate it.
func (w *MySQLWriter) CheckMySQLLoad(ctx context.Context, table string) error {
	schema, err := ResolveRepairSchema(ctx, w)
	if err != nil {
		return err
	}
	var engine string
	var trigger sql.NullString
	err = w.db.QueryRowContext(ctx, `SELECT t.ENGINE,
 (SELECT tr.TRIGGER_NAME FROM information_schema.TRIGGERS tr
 WHERE tr.TRIGGER_SCHEMA=? AND tr.EVENT_OBJECT_TABLE=? AND tr.EVENT_MANIPULATION='INSERT' LIMIT 1)
 FROM information_schema.TABLES t WHERE t.TABLE_SCHEMA=? AND t.TABLE_NAME=? AND t.TABLE_TYPE='BASE TABLE'`, schema, table, schema, table).Scan(&engine, &trigger)
	if err != nil {
		return fmt.Errorf("读取目标表 %s.%s 的写入条件: %w", schema, table, err)
	}
	if engine != "InnoDB" {
		return fmt.Errorf("目标表 %s.%s 使用 %s，无法确认按批回滚，写入需要 InnoDB", schema, table, engine)
	}
	if trigger.Valid {
		return fmt.Errorf("目标表 %s.%s 存在 INSERT 触发器 %s，无法保证原值和写入范围", schema, table, trigger.String)
	}
	return nil
}
