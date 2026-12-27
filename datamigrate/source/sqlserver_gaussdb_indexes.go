package source

import (
	"context"
	"database/sql"
)

// Keep the original non-primary index and column selection. In particular,
// key_ordinal = 0 rows were part of the former XML list, including INCLUDE
// columns. index_column_id makes their relative order deterministic.
const sqlServerGaussDBIndexes = `SELECT i.object_id, i.index_id, t.name, i.name, i.is_unique, c.name
	FROM sys.tables t
	JOIN sys.indexes i ON i.object_id = t.object_id
	JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
	JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
	WHERE t.is_ms_shipped = 0 AND i.type > 0 AND i.is_primary_key = 0
	  AND t.name IN (@scope)`

// GetIndexesForTables reads the SQL Server → GaussDB catalog in source table
// order. Column names stay intact even when they contain the old ", " delimiter.
func (r *SQLServerReader) GetIndexesForTables(ctx context.Context, tables []string) ([]IndexInfo, error) {
	tables = distinctSQLServerNames(tables)
	selected := make(map[string]bool, len(tables))
	for _, table := range tables {
		selected[table] = true
	}
	var indexes []IndexInfo
	var lastObject, lastIndex int64
	err := querySQLServerBatches(ctx, r.db, sqlServerGaussDBIndexes+r.schemaFilter("t.schema_id")+` ORDER BY t.name, i.name, i.object_id, i.index_id, ic.key_ordinal, ic.index_column_id`, tables, func(rows *sql.Rows) error {
		var objectID, indexID int64
		var table, name, column string
		var unique bool
		if err := rows.Scan(&objectID, &indexID, &table, &name, &unique, &column); err != nil {
			return err
		}
		// The catalog collation can match names outside the exact selection.
		if !selected[table] {
			return nil
		}
		if len(indexes) == 0 || objectID != lastObject || indexID != lastIndex {
			indexes = append(indexes, IndexInfo{TableName: table, IndexName: name, IsUnique: unique})
			lastObject, lastIndex = objectID, indexID
		}
		idx := &indexes[len(indexes)-1]
		idx.Columns = append(idx.Columns, column)
		return nil
	}, r.schemaArgs()...)
	if err != nil {
		return nil, err
	}
	return indexes, nil
}
