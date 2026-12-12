package source

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/lib/pq"
)

// Keep the conversion rules of the ordinary paged readers. In particular,
// Oracle auto-increment values must reach MySQL as exact decimal text.
func (r *OracleMySQLReader) StreamMySQLFullTable(ctx context.Context, table string, batch int, ordered bool, consume func([]string, []string, [][]any) error) error {
	if batch <= 0 || consume == nil {
		return fmt.Errorf("MySQL 全库读取需要正数批次大小和回调")
	}
	projection, auto, err := r.autoProjection(ctx, table)
	if err != nil {
		return err
	}
	query := "SELECT " + projection + " FROM " + quoteOracleIdentifier(r.owner) + "." + quoteOracleIdentifier(table)
	return streamMySQLFullTable(ctx, r.db, r, table, query, batch, ordered, func(cols, types []string, rows [][]any) error {
		// A downstream writer may retain the type list until its transaction ends.
		if len(auto) > 0 {
			types = append([]string(nil), types...)
			if e := normalizeOracleMySQLAutoRows(table, auto, cols, types, rows); e != nil {
				return e
			}
		}
		return consume(cols, types, rows)
	})
}

func (r *DaMengReader) StreamMySQLFullTable(ctx context.Context, table string, batch int, ordered bool, consume func([]string, []string, [][]any) error) error {
	query := "SELECT * FROM " + QuotePGIdent(r.schema) + "." + QuotePGIdent(table)
	return streamMySQLFullTable(ctx, r.db, r, table, query, batch, ordered, consume)
}

func streamMySQLFullTable(ctx context.Context, db *sql.DB, r Reader, table, query string, batch int, ordered bool, consume func([]string, []string, [][]any) error) error {
	if batch <= 0 || consume == nil {
		return fmt.Errorf("MySQL 全库读取需要正数批次大小和回调")
	}
	oracle := r.DBType() == "oracle"
	if ordered {
		keys, err := r.GetPrimaryKey(ctx, table)
		if err != nil {
			return fmt.Errorf("读取表 %s 的排序主键: %w", table, err)
		}
		if len(keys) > 0 {
			// Oracle's TO_CHAR identity projection has the column's name.
			// Qualify the source key to sort numerically, not by its text alias.
			order := make([]string, len(keys))
			for i, key := range keys {
				order[i] = QuotePGIdent(table) + "." + QuotePGIdent(key)
			}
			query += " ORDER BY " + strings.Join(order, ", ")
		} else if oracle {
			query += " ORDER BY ROWID"
		}
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	normalize := func(values []any, types []string) {
		for i, v := range values {
			switch types[i] {
			case "CHAR", "VARCHAR", "VARCHAR2", "CLOB":
			case "NCHAR", "NVARCHAR2", "NCLOB", "LONG":
				if !oracle {
					continue
				}
			case "TEXT", "LONGVARCHAR":
				if oracle {
					continue
				}
			default:
				continue
			}
			switch x := v.(type) {
			case []byte:
				values[i] = strings.ReplaceAll(string(x), "\x00", "")
			case string:
				values[i] = strings.ReplaceAll(x, "\x00", "")
			}
		}
	}
	return streamSQLBatches(ctx, rows, batch, nil, streamRowFormat{maxBatchBytes: 8 << 20}, normalize, consume)
}

// Only classify a table as ordinary if it passes the same catalog predicates
// used by pgPartitionMetadata. Return ambiguous rows to the full inspector.
func (r *PostgresReader) NonPartitionedTables(ctx context.Context, names []string) (map[string]bool, error) {
	if len(names) == 0 {
		return nil, nil
	}
	if err := r.partitionProfile(ctx); err != nil {
		return nil, err
	}
	query := "SELECT c.relname FROM " + r.qcat("pg_class") + " c JOIN " + r.qcat("pg_namespace") + " n ON n.oid=c.relnamespace" +
		" WHERE n.nspname=$1 AND c.relname=ANY($2) AND c.relkind='r' AND NOT EXISTS (SELECT 1 FROM " + r.qcat("pg_inherits") + " h WHERE h.inhparent=c.oid OR h.inhrelid=c.oid)"
	if r.profile.Fields["pg_class.parttype"] {
		query += " AND c.parttype NOT IN ('p','s')"
	}
	if r.profile.Fields["pg_partition.parentid"] {
		query += " AND NOT EXISTS (SELECT 1 FROM " + r.qcat("pg_partition") + " part WHERE part.parentid=c.oid)"
	}
	return ordinaryMySQLSourceTables(ctx, r.db, query, r.schema, pq.Array(names))
}

func (r *OracleMySQLReader) NonPartitionedTables(ctx context.Context, names []string) (map[string]bool, error) {
	return ordinaryOracleStyleTables(ctx, r.db, r.owner, names, true)
}
func (r *DaMengReader) NonPartitionedTables(ctx context.Context, names []string) (map[string]bool, error) {
	return ordinaryOracleStyleTables(ctx, r.db, r.schema, names, false)
}
func ordinaryOracleStyleTables(ctx context.Context, db *sql.DB, schema string, names []string, oracle bool) (map[string]bool, error) {
	if len(names) == 0 {
		return nil, nil
	}
	args := []any{schema}
	marks := make([]string, len(names)+1)
	for i := range marks {
		marks[i] = "?"
		if oracle {
			marks[i] = fmt.Sprintf(":%d", i+1)
		}
		if i > 0 {
			args = append(args, names[i-1])
		}
	}
	query := "SELECT t.TABLE_NAME FROM ALL_TABLES t WHERE t.OWNER=" + marks[0] + " AND t.TABLE_NAME IN (" + strings.Join(marks[1:], ",") + ") AND NOT EXISTS (SELECT 1 FROM ALL_PART_TABLES p WHERE p.OWNER=t.OWNER AND p.TABLE_NAME=t.TABLE_NAME)"
	return ordinaryMySQLSourceTables(ctx, db, query, args...)
}

func ordinaryMySQLSourceTables(ctx context.Context, db *sql.DB, query string, args ...any) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ordinary := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		_, seen := ordinary[name]
		ordinary[name] = !seen
	}
	return ordinary, rows.Err()
}
