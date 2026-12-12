package target

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"

	"dbgold/datamigrate/source"
)

// The raw native projection is deliberately isolated from convertRow, which
// is used by cross-database jobs and the historical MySQL recovery path.
func (w *MySQLWriter) copyNativeMySQL(ctx context.Context, table string, cols, types []string, rows [][]any) error {
	if len(cols) == 0 || len(types) != len(cols) {
		return fmt.Errorf("表 %s 的写入列数 %d 或源类型数量 %d 无效", table, len(cols), len(types))
	}
	layout := mysqlInsertLayout{params: len(cols)}
	exprs := make([]string, len(types))
	spatial := make([]bool, len(types))
	for i, typ := range types {
		kind, ok := strings.CutPrefix(typ, source.NativeMySQLTypePrefix)
		if !ok || kind == "" {
			return fmt.Errorf("表 %s 列 %s 缺少 MySQL 原值类型", table, cols[i])
		}
		switch kind {
		case "bit", "enum", "set":
			exprs[i] = "CAST(? AS UNSIGNED)"
		case "json":
			exprs[i] = "CONVERT(? USING utf8mb4)"
		default:
			exprs[i] = "?"
			if _, ok := source.MySQLSpatialSubtype(kind); ok {
				spatial[i] = true
				layout.params++
				exprs[i] = "ST_GeomFromWKB(?, ?)"
			}
		}
	}
	if layout.params > mysqlInsertMaxParams {
		return fmt.Errorf("表 %s 单行参数数 %d 超过 MySQL 上限", table, layout.params)
	}
	layout.tuple = "(" + strings.Join(exprs, ", ") + ")"
	layout.bind = func(values, row []any) (int, error) {
		if layout.params == len(row) {
			copy(values, row)
			return 0, nil
		}
		n := 0
		for i, value := range row {
			if !spatial[i] {
				values[n] = value
				n++
				continue
			}
			if value == nil {
				values[n], values[n+1] = nil, nil
			} else {
				data, ok := value.([]byte)
				if !ok || len(data) < 9 {
					return i, fmt.Errorf("空间值缺少 SRID 或 WKB")
				}
				values[n], values[n+1] = data[4:], int64(binary.BigEndian.Uint32(data[:4]))
			}
			n += 2
		}
		return 0, nil
	}
	conn, packet, restore, err := w.mysqlInsertSession(ctx, true)
	if err != nil {
		return err
	}
	defer restore()
	return w.insertMySQLPage(ctx, conn, packet, table, cols, rows, layout)
}

// NativeMySQLRecoveryColumns keeps generated columns in the frozen validation
// scope. INSERT triggers matter only if the recovery includes a data reload.
func (w *MySQLWriter) NativeMySQLRecoveryColumns(ctx context.Context, table string, reload bool) ([]source.ColumnInfo, error) {
	if reload {
		if err := w.CheckMySQLLoad(ctx, table); err != nil {
			return nil, err
		}
	}
	return inspectColumns(ctx, w, table)
}
