package target

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"

	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
)

// MySQLEmptyColumnTypes reads only column metadata. In particular this must
// not use recovery preflight, which also checks existing constraints.
func MySQLEmptyColumnTypes(ctx context.Context, w Writer, table string) (map[string]string, error) {
	schema, err := ResolveRepairSchema(ctx, w)
	if err != nil {
		return nil, err
	}
	types, _, err := readRepairTableTypes(ctx, w, repair.Object{Schema: schema, TargetName: table})
	return types, err
}

var emptyVaryingType = regexp.MustCompile(`^(VARCHAR2?|NVARCHAR2?|CHARACTER VARYING)(?:\s*\(\s*(?:MAX|[1-9][0-9]*)(?:\s+(CHAR|BYTE))?\s*\))?$`)

// Match the full scalar type. For example, character varying(1)[] is an array.
func mysqlEmptyCast(t string) (string, error) {
	typ := strings.ToUpper(strings.TrimSpace(t))
	if typ == "TEXT" {
		return "TEXT", nil
	}
	m := emptyVaryingType.FindStringSubmatch(typ)
	if m == nil {
		return "", fmt.Errorf("目标类型 %q 无法确认可无损保存空串，需要变长字符列", t)
	}
	base, unit := m[1], m[2]
	if base == "CHARACTER VARYING" {
		base = "VARCHAR"
	}
	if unit != "" {
		unit = " " + unit
	}
	return base + "(1" + unit + ")", nil
}

type emptyTextQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// CheckMySQLZeroLengthChar runs on the actual applying transaction for CDC.
// Check the literal used in DDL as well as the parameter used by DML.
func CheckMySQLZeroLengthChar(ctx context.Context, db emptyTextQueryer, product, targetType string) error {
	if product == "oracle" {
		return fmt.Errorf("Oracle 会把空串转换为 NULL")
	}
	cast, err := mysqlEmptyCast(targetType)
	if err != nil {
		return err
	}
	if cast == "TEXT" && !source.IsPGFamily(product) {
		return fmt.Errorf("无法确认 %s 的 TEXT 大对象绑定能保留空串，请使用变长字符列", product)
	}
	bind, suffix := "$1", ""
	switch {
	case product == "dameng" || product == "xugu":
		bind, suffix = "?", " FROM DUAL"
	case product == "sqlserver":
		bind = "@p1"
	case !source.IsPGFamily(product) && product != "gbase8a":
		return fmt.Errorf("无法确认 %s 的空串语义", product)
	}
	query := "SELECT CAST('' AS " + cast + "), CAST(" + bind + " AS " + cast + ")" + suffix
	if product == "gbase8a" {
		// GCluster uses interpolated MySQL text parameters for INSERT.
		query = "SELECT '', ?"
	}
	var literal, bound sql.NullString
	if err := db.QueryRowContext(ctx, query, "").Scan(&literal, &bound); err != nil {
		return fmt.Errorf("无法确认 %s 的空串语义: %w", product, err)
	}
	if !literal.Valid || !bound.Valid {
		return fmt.Errorf("%s 当前兼容模式会把空串转换为 NULL", product)
	}
	if literal.String != "" || bound.String != "" {
		return fmt.Errorf("%s 会改变空串的长度", product)
	}
	return nil
}

// CheckMySQLEmptyTarget is read-only and cached by the caller for this plan.
func CheckMySQLEmptyTarget(ctx context.Context, w Writer, targetType string) error {
	if oscar, ok := w.(*OscarWriter); ok {
		return oscar.checkMySQLEmptyText(ctx, targetType)
	}
	if w.DBType() == "oracle" {
		return CheckMySQLZeroLengthChar(ctx, nil, "oracle", targetType)
	}
	a, err := repairAccess(w)
	if err != nil {
		return fmt.Errorf("无法确认 %s 的空串语义", w.DBType())
	}
	return CheckMySQLZeroLengthChar(ctx, a.db, w.DBType(), targetType)
}

func (w *OscarWriter) checkMySQLEmptyText(ctx context.Context, targetType string) error {
	cast, err := mysqlEmptyCast(targetType)
	if err != nil {
		return err
	}
	b, ok := w.bridge.(interface {
		OpenBoundCursor(context.Context, uint64, string, ...string) (uint64, error)
		FetchCursor(context.Context, uint64, int, int) ([][]any, bool, error)
		CloseCursor(context.Context, uint64) error
	})
	if !ok {
		return fmt.Errorf("神通 JDBC 连接无法核验空串绑定")
	}
	query := "SELECT CAST('' AS " + cast + "), CAST(? AS " + cast + ")"
	id, err := b.OpenBoundCursor(ctx, w.session, query, "")
	if err != nil {
		return fmt.Errorf("神通空串检查失败: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = b.CloseCursor(closeCtx, id)
	}()
	rows, _, err := b.FetchCursor(ctx, id, 1, 4096)
	if err != nil {
		return fmt.Errorf("神通空串回读失败: %w", err)
	}
	if len(rows) != 1 || len(rows[0]) != 2 || rows[0][0] != "" || rows[0][1] != "" {
		return fmt.Errorf("神通当前兼容模式无法原样回读空串")
	}
	return nil
}
