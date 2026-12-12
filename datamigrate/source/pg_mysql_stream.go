package source

import (
	"context"
	"fmt"
	"strings"
)

// StreamPGMySQLRows keeps one result set open for the full table. Without a
// primary key the cursor itself supplies continuity, so no ctid sort is needed.
func (r *PostgresReader) StreamPGMySQLRows(ctx context.Context, table string, keys []string, batchSize int, columns []ColumnInfo, consume func([]string, []string, [][]any) error) error {
	if batchSize <= 0 || consume == nil {
		return fmt.Errorf("PG 流式读取需要正数批次大小和回调")
	}
	query := "SELECT " + pgMySQLCopyProjection(columns, false) + " FROM " + QuotePGIdent(r.schema) + "." + QuotePGIdent(table)
	if len(keys) != 0 {
		order := make([]string, len(keys))
		for i, key := range keys {
			order[i] = QuotePGIdent(key)
		}
		query += " ORDER BY " + strings.Join(order, ", ")
	}
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	normalize := func(values []any, types []string) {
		for i, value := range values {
			if b, ok := value.([]byte); ok && types[i] != "BYTEA" {
				values[i] = string(b)
			}
		}
	}
	return streamSQLBatches(ctx, rows, batchSize, nil, streamRowFormat{emptyNilBytes: true, maxBatchBytes: 8 << 20}, normalize, consume)
}
