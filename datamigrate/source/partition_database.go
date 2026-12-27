package source

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ReadPartitionMetadata reuses source catalog readers for target verification.
// It neither opens/closes db nor executes DDL or evaluates source expressions.
func ReadPartitionMetadata(ctx context.Context, db *sql.DB, product, schema, table string, versions ...string) (*PartitionSpec, error) {
	switch product {
	case "xugu":
		return readXuguPartitionMetadata(ctx, db, schema, table)
	case "mysql":
		return (&MySQLReader{db: db, dbName: schema}).PartitionMetadata(ctx, table)
	case "oracle":
		return (&OracleReader{db: db, owner: schema}).PartitionMetadata(ctx, table)
	case "sqlserver":
		return sqlServerPartitionMetadata(ctx, db, schema, table)
	case "dameng":
		return (&DaMengReader{db: db, schema: schema}).PartitionMetadata(ctx, table)
	default:
		if IsPGFamily(product) {
			version := ""
			if len(versions) > 0 {
				version = versions[0]
			}
			return (&PostgresReader{db: db, schema: schema, profile: PGProfile{Product: product, Version: version}}).PartitionMetadata(ctx, table)
		}
		return nil, fmt.Errorf("数据库 %s 缺少分区目录适配器", product)
	}
}

func ReadPartitionRoots(ctx context.Context, db *sql.DB, product, schema string) (map[string]string, error) {
	switch product {
	case "mysql":
		return (&MySQLReader{db: db, dbName: schema}).PartitionRoots(ctx)
	case "oracle":
		return (&OracleReader{db: db, owner: schema}).PartitionRoots(ctx)
	case "sqlserver":
		return (&SQLServerReader{db: db, dbName: schema}).PartitionRoots(ctx)
	case "dameng":
		return (&DaMengReader{db: db, schema: schema}).PartitionRoots(ctx)
	default:
		if IsPGFamily(product) {
			return (&PostgresReader{db: db, schema: schema, profile: PGProfile{Product: product}}).PartitionRoots(ctx)
		}
		return nil, fmt.Errorf("数据库 %s 缺少分区根表目录适配器", product)
	}
}

// CountPartitionRows returns native physical-leaf counts, never predicates
// reconstructed from untrusted source expressions. Keys are schema.name, or the
// native ordinal for SQL Server, matching the persistent partition mapping.
func CountPartitionRows(ctx context.Context, db *sql.DB, product, schema, table string, spec *PartitionSpec) (map[string]int64, error) {
	return countPartitionRows(ctx, db, product, schema, table, spec)
}

func countPartitionRows(ctx context.Context, db partitionQueryer, product, schema, table string, spec *PartitionSpec) (map[string]int64, error) {
	if spec == nil || spec.Unsupported != "" {
		return nil, fmt.Errorf("缺少可核验的完整分区结构")
	}
	result := map[string]int64{}
	qualified := func(owner, name string) string { return QuotePGIdent(owner) + "." + QuotePGIdent(name) }
	if product == "sqlserver" {
		function := strings.TrimPrefix(spec.Algorithm, "sqlserver-range:")
		if function == spec.Algorithm || function == "" || len(spec.Keys) != 1 || spec.Keys[0].Column == "" {
			return nil, fmt.Errorf("缺少 SQL Server 原生分区函数或分区键")
		}
		owner := schema
		if owner == "" {
			owner = "dbo"
		}
		query := "SELECT $PARTITION." + quoteMSSQL(function) + "(" + quoteMSSQL(spec.Keys[0].Column) + "),COUNT_BIG(*) FROM " + quoteMSSQL(owner) + "." + quoteMSSQL(table) + " GROUP BY $PARTITION." + quoteMSSQL(function) + "(" + quoteMSSQL(spec.Keys[0].Column) + ")"
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for _, part := range spec.Partitions {
			result[part.Name] = 0
		}
		for rows.Next() {
			var ordinal string
			var count int64
			if err := rows.Scan(&ordinal, &count); err != nil {
				return nil, err
			}
			if _, known := result[ordinal]; !known {
				return nil, fmt.Errorf("发现冻结目录外的 SQL Server 分区 %s", ordinal)
			}
			result[ordinal] = count
		}
		return result, rows.Err()
	}
	var leaves []partitionCountQuery
	batched, _ := ctx.Value(partitionCountBatchKey{}).(bool)
	var visit func(*PartitionSpec, bool) error
	visit = func(current *PartitionSpec, nested bool) error {
		if current.Unsupported != "" {
			return fmt.Errorf("子分区结构不可核验: %s", current.Unsupported)
		}
		for _, part := range current.Partitions {
			if part.Subpartition != nil {
				if product == "xugu" && (nested || part.Subpartition.Method != "HASH" || len(part.Subpartition.Partitions) != 1 || part.Subpartition.Partitions[0].XuguTemplateName == "" || part.Subpartition.Partitions[0].Name != part.Name) {
					return fmt.Errorf("虚谷二级物理计数需要单桶模板与所属父分区")
				}
				if err := visit(part.Subpartition, true); err != nil {
					return err
				}
				continue
			}
			owner := part.Schema
			if owner == "" {
				owner = schema
			}
			key := part.Name
			if owner != "" {
				key = owner + "." + part.Name
			}
			if _, duplicate := result[key]; duplicate {
				return fmt.Errorf("分区叶身份重复: %s", key)
			}
			var query string
			switch product {
			case "mysql":
				query = "SELECT COUNT(*) FROM " + mysqlOracleIdent(schema) + "." + mysqlOracleIdent(table) + " PARTITION (" + mysqlOracleIdent(part.Name) + ")"
			case "xugu":
				// For a one-bucket template, its parent slice is exactly one physical leaf.
				query = "SELECT COUNT(*) FROM " + qualified(schema, table) + " PARTITION (" + QuotePGIdent(part.Name) + ")"
			case "oracle", "dameng":
				kind := "PARTITION"
				if nested {
					kind = "SUBPARTITION"
				}
				query = "SELECT COUNT(*) FROM " + qualified(schema, table) + " " + kind + " (" + QuotePGIdent(part.Name) + ")"
			default:
				if !IsPGFamily(product) {
					return fmt.Errorf("数据库 %s 缺少原生叶分区计数", product)
				}
				if strings.HasPrefix(spec.Algorithm, "pg_partition:") {
					kind := "PARTITION"
					if nested {
						kind = "SUBPARTITION"
					}
					query = "SELECT COUNT(*) FROM " + qualified(schema, table) + " " + kind + " (" + QuotePGIdent(part.Name) + ")"
				} else {
					query = "SELECT COUNT(*) FROM ONLY " + qualified(owner, part.Name)
				}
			}
			if batched {
				result[key] = 0 // reserve identity before issuing any grouped reads
				leaves = append(leaves, partitionCountQuery{key, query})
				continue
			}
			count, err := readPartitionCount(ctx, db, query)
			if err != nil {
				return err
			}
			result[key] = count
		}
		return nil
	}
	if err := visit(spec, false); err != nil {
		return nil, err
	}
	for batch := range slices.Chunk(leaves, 32) {
		if err := readPartitionCountBatch(ctx, db, batch, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (r *MySQLReader) CountPartitionRows(ctx context.Context, table string, spec *PartitionSpec) (map[string]int64, error) {
	return countPartitionRows(ctx, r, "mysql", r.dbName, table, spec)
}
func (r *PostgresReader) CountPartitionRows(ctx context.Context, table string, spec *PartitionSpec) (map[string]int64, error) {
	return countPartitionRows(ctx, r.db, "postgres", r.schema, table, spec)
}
func (r *OracleReader) CountPartitionRows(ctx context.Context, table string, spec *PartitionSpec) (map[string]int64, error) {
	return countPartitionRows(ctx, r.db, "oracle", r.owner, table, spec)
}
func (r *DaMengReader) CountPartitionRows(ctx context.Context, table string, spec *PartitionSpec) (map[string]int64, error) {
	return countPartitionRows(ctx, r.db, "dameng", r.schema, table, spec)
}
func (r *SQLServerReader) CountPartitionRows(ctx context.Context, table string, spec *PartitionSpec) (map[string]int64, error) {
	schema := r.schema
	if schema == "" && spec != nil && len(spec.Partitions) > 0 && spec.Partitions[0].Schema != "" {
		schema = spec.Partitions[0].Schema
	}
	return countPartitionRows(ctx, r.db, "sqlserver", schema, table, spec)
}

type partitionCountBatchKey struct{}

// WithBatchedPartitionCounts groups the existing exact leaf queries for this
// migration only. Ordinals are local to the query, not database identifiers.
func WithBatchedPartitionCounts(ctx context.Context) context.Context {
	return context.WithValue(ctx, partitionCountBatchKey{}, true)
}

type partitionCountQuery struct{ key, query string }

func readPartitionCount(ctx context.Context, db partitionQueryer, query string) (int64, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return 0, err
	}
	var count int64
	if !rows.Next() {
		err = rows.Err()
		if err == nil {
			err = fmt.Errorf("叶分区计数缺少结果")
		}
	} else if err = rows.Scan(&count); err == nil {
		if rows.Next() {
			err = fmt.Errorf("叶分区计数返回多个结果")
		} else {
			err = rows.Err()
		}
	}
	closeErr := rows.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, err
	}
	if count < 0 {
		return 0, fmt.Errorf("叶分区计数为负数: %d", count)
	}
	return count, nil
}

func readPartitionCountBatch(ctx context.Context, db partitionQueryer, batch []partitionCountQuery, counts map[string]int64) error {
	if len(batch) == 1 {
		n, err := readPartitionCount(ctx, db, batch[0].query)
		counts[batch[0].key] = n
		return err
	}
	queries := make([]string, len(batch))
	for i, leaf := range batch {
		queries[i] = "SELECT " + strconv.Itoa(i) + "," + strings.TrimPrefix(leaf.query, "SELECT ")
	}
	rows, err := db.QueryContext(ctx, strings.Join(queries, " UNION ALL "))
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := make([]bool, len(batch))
	for rows.Next() {
		var idx int
		var n int64
		if err := rows.Scan(&idx, &n); err != nil {
			return err
		}
		if idx < 0 || idx >= len(batch) || seen[idx] || n < 0 {
			return fmt.Errorf("叶分区计数序号重复或结果无效: %d", idx)
		}
		seen[idx] = true
		counts[batch[idx].key] = n
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if i := slices.Index(seen, false); i >= 0 {
		return fmt.Errorf("叶分区 %s 计数缺少结果", batch[i].key)
	}
	return nil
}
