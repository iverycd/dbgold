package target

import (
	"context"
	"fmt"
	"strings"

	"dbgold/datamigrate/source"
)

type mysqlFullLoadKey struct{}

type mysqlFullLoadScope struct {
	all    bool
	tables map[string]bool
}

// WithMySQLFullLoad enables multi-row writes for a full load whose targets
// are all known to be InnoDB. Recovery and other jobs keep their own context.
func WithMySQLFullLoad(ctx context.Context) context.Context {
	return context.WithValue(ctx, mysqlFullLoadKey{}, mysqlFullLoadScope{all: true})
}

// WithMySQLInnoDBTables limits multi-row writes to the verified physical
// targets of a data-only load. An empty list keeps every table on scalar writes.
func WithMySQLInnoDBTables(ctx context.Context, names []string) context.Context {
	tables := make(map[string]bool, len(names))
	for _, name := range names {
		tables[name] = true
	}
	return context.WithValue(ctx, mysqlFullLoadKey{}, mysqlFullLoadScope{tables: tables})
}

func (w *MySQLWriter) useMySQLFullLoad(ctx context.Context, table string) bool {
	scope, _ := ctx.Value(mysqlFullLoadKey{}).(mysqlFullLoadScope)
	return (scope.all || scope.tables[table]) &&
		(source.IsPGFamily(w.srcType) || w.srcType == "oracle" || w.srcType == "dameng" || w.srcType == "oscar")
}

func (w *MySQLWriter) copyMySQLFullLoad(ctx context.Context, table string, cols, types []string, rows [][]any) error {
	if len(cols) == 0 || len(cols) > mysqlInsertMaxParams {
		return fmt.Errorf("表 %s 的写入列数 %d 无效", table, len(cols))
	}
	conn, packet, restore, err := w.mysqlInsertSession(ctx, false)
	if err != nil {
		return err
	}
	defer restore()
	if w.srcType == "oscar" && w.oscarMaxPacket > 0 {
		packet = min(packet, w.oscarMaxPacket)
	}
	layout := mysqlInsertLayout{
		tuple:  "(" + strings.Repeat("?, ", len(cols)-1) + "?)",
		params: len(cols),
		bind: func(values, row []any) (int, error) {
			w.convertMySQLValues(values, row, types)
			if w.srcType == "oscar" {
				return checkOscarMySQLValues(values, packet)
			}
			return 0, nil
		},
	}
	return w.insertMySQLPage(ctx, conn, packet, table, cols, rows, layout)
}
