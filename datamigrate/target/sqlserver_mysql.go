package target

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"dbgold/datamigrate/valueconv"
)

func (w *MySQLWriter) sqlServerMySQLSession(ctx context.Context) (*sql.Conn, int64, func(), error) {
	return w.mysqlInsertSession(ctx, false)
}

func (w *MySQLWriter) copySQLServerMySQL(ctx context.Context, table string, cols, types []string, rows [][]any) error {
	if len(cols) == 0 || len(types) != len(cols) || len(cols) > mysqlInsertMaxParams {
		return fmt.Errorf("表 %s 的写入列数 %d 或源类型数量 %d 无效", table, len(cols), len(types))
	}
	conn, packet, restore, err := w.sqlServerMySQLSession(ctx)
	if err != nil {
		return err
	}
	defer restore()
	layout := mysqlInsertLayout{
		tuple:  "(" + strings.Repeat("?, ", len(cols)-1) + "?)",
		params: len(cols),
		bind: func(values, row []any) (int, error) {
			for j, raw := range row {
				v, err := valueconv.SQLServerMySQL(raw, types[j])
				if err != nil {
					return j, err
				}
				values[j] = v
			}
			return 0, nil
		},
	}
	return w.insertMySQLPage(ctx, conn, packet, table, cols, rows, layout)
}
