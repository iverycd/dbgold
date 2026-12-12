package target

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
)

// Never return a changed default database, creation sql_mode or character set
// to the shared pool. DDL executes outside the data workers' transactions.
func (w *MySQLWriter) nativeDDLSession(ctx context.Context, schema string, p *repair.NativeMySQLPlan) (*sql.Conn, func(), error) {
	actual, err := ResolveRepairSchema(ctx, w)
	if err != nil {
		return nil, nil, err
	}
	if p == nil || schema == "" || schema != actual {
		return nil, nil, fmt.Errorf("目标库与 MySQL 迁移计划不一致")
	}
	conn, close, err := disposableRepairConnection(ctx, w.db)
	if err != nil {
		return nil, nil, err
	}
	fail := func(err error) (*sql.Conn, func(), error) { close(); return nil, nil, err }
	var uuid, user string
	var fold int
	if err = conn.QueryRowContext(ctx, "SELECT @@server_uuid, @@lower_case_table_names, CURRENT_USER()").Scan(&uuid, &fold, &user); err != nil {
		return fail(err)
	}
	if uuid != p.TargetUUID || uuid == p.SourceUUID && (schema == p.SourceSchema || fold != 0 && strings.EqualFold(schema, p.SourceSchema)) {
		return fail(fmt.Errorf("目标实例已变化或与源库相同，停止执行"))
	}
	if p.Definer != "" && p.Definer != user {
		return fail(fmt.Errorf("目标触发器账号已变化，计划 %s，当前 %s", p.Definer, user))
	}
	if _, err = executeTargetSQL(ctx, conn, "USE "+w.quoteIdent(schema)); err != nil {
		return fail(err)
	}
	if _, err = executeTargetSQL(ctx, conn, "SET SESSION sql_mode=?, SESSION foreign_key_checks=1, SESSION time_zone='+00:00'", p.SQLMode); err != nil {
		return fail(err)
	}
	if p.Charset != "" {
		if _, err = executeTargetSQL(ctx, conn, "SET SESSION character_set_client=?, SESSION collation_connection=?", p.Charset, p.Collation); err != nil {
			return fail(err)
		}
	}
	return conn, close, nil
}

// CheckNativeMySQLSession tests the frozen trigger creation settings on a
// disposable connection without executing any schema or data changes.
func (w *MySQLWriter) CheckNativeMySQLSession(ctx context.Context, schema string, p *repair.NativeMySQLPlan) error {
	_, close, err := w.nativeDDLSession(ctx, schema, p)
	if err == nil {
		close()
	}
	return err
}

func (w *MySQLWriter) ExecuteNativeMySQLDDL(ctx context.Context, schema string, p *repair.NativeMySQLPlan, ss []dialect.Statement) error {
	conn, close, err := w.nativeDDLSession(ctx, schema, p)
	if err != nil {
		return err
	}
	defer close()
	for _, s := range ss {
		if _, err = execObserved(ctx, conn, s.SQL); err != nil {
			return err
		}
	}
	return nil
}

func ValidateNativeMySQLRepair(obj repair.Object, units []repair.Unit) error {
	if !obj.TrustedNativeMySQL() || !pgFamilyRetryable(obj.Status) || len(units) == 0 || len(obj.Units) != len(units) {
		return fmt.Errorf("MySQL 同构补迁需要完整且可重试的原始计划")
	}
	for i, u := range units {
		old := obj.Units[i]
		if u.ID == "" || u.ID != old.ID || u.Status != old.Status || u.SQL != old.SQL || u.OriginalSQL != old.OriginalSQL || u.Destructive != old.Destructive {
			return fmt.Errorf("MySQL 补迁步骤 %d 与冻结计划不一致", i+1)
		}
		if u.Status == "succeeded" && !u.Selected {
			continue
		}
		sqlText := strings.ToUpper(strings.TrimSpace(u.SQL))
		if !u.Selected || !old.Selected || u.Destructive || !pgFamilyRetryable(u.Status) || !(strings.HasPrefix(sqlText, "CREATE ") || strings.HasPrefix(sqlText, "ALTER ")) {
			return fmt.Errorf("MySQL 补迁不允许重放删除、已执行或结果未知的步骤 %d", i+1)
		}
	}
	return nil
}
func executeNativeMySQLRepair(ctx context.Context, w Writer, obj repair.Object, units []repair.Unit, onStep func([]repair.Unit) error) ([]repair.Unit, error) {
	out := repair.AttemptUnits(units)
	if err := ValidateNativeMySQLRepair(obj, out); err != nil {
		return out, err
	}
	mw, ok := w.(*MySQLWriter)
	if !ok {
		return out, fmt.Errorf("MySQL 同构补迁需要 MySQL 目标库")
	}
	indices, err := selectedRepairSteps(out)
	if err != nil {
		return out, err
	}
	conn, close, err := mw.nativeDDLSession(ctx, obj.Schema, obj.NativeMySQL)
	if err != nil {
		return out, err
	}
	defer close()
	err = runRepairSteps(ctx, out, indices, nil, func(i int) error { _, e := executeTargetSQL(ctx, conn, out[i].SQL); return e }, onStep)
	return out, err
}
