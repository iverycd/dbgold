package source

import (
	"context"
	"fmt"
	"strings"
)

// StreamPGMySQLNumericRows reads only the columns requiring exact numeric
// validation. One result set covers ordinary and partitioned tables without
// repeated OFFSET scans or loading unrelated large binary/text values.
func (r *PostgresReader) StreamPGMySQLNumericRows(ctx context.Context, table string, columns []string, batchSize int, consume func([]string, []string, [][]any) error) error {
	if len(columns) == 0 {
		return fmt.Errorf("数值校验需要至少一列")
	}
	projection := make([]string, len(columns))
	for i, column := range columns {
		projection[i] = QuotePGIdent(column)
	}
	query := "SELECT " + strings.Join(projection, ", ") + " FROM " + QuotePGIdent(r.schema) + "." + QuotePGIdent(table)
	return streamPartitionQuery(ctx, r.db, query, batchSize, nil, nil, consume)
}
