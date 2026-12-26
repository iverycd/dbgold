package source

import (
	"context"
	"database/sql"
	"fmt"
)

// ReadNonPartitionedTables reuses the native readers on a caller-owned
// connection. A name without positive ordinary-table proof must still go
// through ReadPartitionMetadata before deciding how to count its rows.
func ReadNonPartitionedTables(ctx context.Context, db *sql.DB, product, schema string, names []string) (map[string]bool, error) {
	switch product {
	case "mysql":
		return (&MySQLReader{db: db, dbName: schema}).NonPartitionedTables(ctx, names)
	case "dameng":
		return (&DaMengReader{db: db, schema: schema}).NonPartitionedTables(ctx, names)
	default:
		if IsPGFamily(product) {
			return (&PostgresReader{db: db, schema: schema, profile: PGProfile{Product: product}}).NonPartitionedTables(ctx, names)
		}
		return nil, fmt.Errorf("数据库 %s 缺少非分区表目录适配器", product)
	}
}
