package target

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"slices"

	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/repair"
)

func disposableRepairConnection(ctx context.Context, db *sql.DB) (*sql.Conn, func(), error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	close := func() {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
	}
	return conn, close, nil
}

func repairSchemaSQL(family string, w Writer, schema string) string {
	switch family {
	case "postgres":
		return "SET search_path TO " + w.Dialect().QuoteIdent(schema)
	case "dameng":
		return "SET SCHEMA " + w.Dialect().QuoteIdent(schema)
	case "xugu":
		return "SET CURRENT SCHEMA " + w.Dialect().QuoteIdent(schema)
	case "oracle":
		return "ALTER SESSION SET CURRENT_SCHEMA = " + w.Dialect().QuoteIdent(schema)
	case "mysql":
		return "USE " + w.Dialect().QuoteIdent(schema)
	}
	return ""
}

// Each selected editor document is one driver call on the bound session.
// Generated object plans can refer to completely different SQL and objects.
func executeManualRepairSQL(ctx context.Context, w Writer, obj repair.Object, units []repair.Unit, onStep func([]repair.Unit) error) ([]repair.Unit, error) {
	out := slices.Clone(units)
	var checkXuguCase bool
	if w.DBType() == "xugu" {
		var err error
		checkXuguCase, err = validateXuguManualRepair(obj, out)
		if err != nil {
			return out, err
		}
	}
	selected, err := selectedRepairSteps(out)
	if err != nil {
		return out, err
	}
	if oscar, ok := w.(*OscarWriter); ok {
		execute := func(i int) error { return failure.TargetDriver(oscar.bridge.Exec(ctx, oscar.session, out[i].SQL)) }
		return out, runRepairSteps(ctx, out, selected, nil, execute, onStep)
	}
	a, err := repairAccess(w)
	if err != nil {
		return out, err
	}
	schema, err := ResolveRepairSchema(ctx, w)
	if err != nil {
		return out, err
	}
	if a.family == "xugu" && schema != obj.Schema {
		return out, fmt.Errorf("虚谷执行会话的 Schema 与原修复对象不一致")
	}
	conn, close, err := disposableRepairConnection(ctx, a.db)
	if err != nil {
		return out, err
	}
	defer close()
	if useSchema := repairSchemaSQL(a.family, w, schema); useSchema != "" {
		if _, err = conn.ExecContext(ctx, useSchema); err != nil {
			return out, err
		}
	}
	if checkXuguCase {
		hint := fmt.Sprintf("请使用原大小写并为目标 Schema 和对象名加双引号（原 Schema %s）", w.Dialect().QuoteIdent(schema))
		var sensitive bool
		if err = conn.QueryRowContext(ctx, "SHOW cata_case_sensitive").Scan(&sensitive); err != nil {
			return out, fmt.Errorf("无法确认虚谷目标的标识符大小写设置，%s: %w", hint, err)
		}
		if sensitive {
			return out, fmt.Errorf("虚谷目标区分标识符大小写，%s", hint)
		}
	}
	if a.family == "xugu" && repairKind(obj.Kind) == "table" {
		var count int
		if err = conn.QueryRowContext(ctx, xuguTableExists, schema, obj.TargetName).Scan(&count); err != nil {
			return out, fmt.Errorf("核对虚谷目标表是否存在: %w", err)
		}
		if count != 0 {
			return out, fmt.Errorf("虚谷目标表 %s.%s 已存在，手工修复只能创建缺失的表", schema, obj.TargetName)
		}
	}
	err = runRepairSteps(ctx, out, selected, nil, func(i int) error {
		_, err := executeTargetSQL(ctx, conn, out[i].SQL)
		return err
	}, onStep)
	invalidateRecoveryCache(w)
	return out, err
}
